package jobbuild

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	sdpv1alpha1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1alpha1"
)

// ---------- mergeReleaseValues: pure merge semantics ----------

// unmarshalValues parses merged YAML back into a typed document so assertions
// pin semantics (value, type, nesting) rather than the serializer's quoting
// style — sigs.k8s.io/yaml round-trips through JSON and may add or drop
// quotes without changing meaning.
func unmarshalValues(t *testing.T, out string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("merged values are not valid YAML: %v\n%s", err, out)
	}
	return doc
}

func dig(t *testing.T, doc map[string]any, path ...string) any {
	t.Helper()
	var cur any = doc
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %v is not a map", path, cur)
		}
		cur = m[p]
	}
	return cur
}

func TestMergeReleaseValues_EnvironmentWinsAndKeepsStructure(t *testing.T) {
	spec := &sdpv1alpha1.ReleaseSpec{
		// template tier: flat dotted paths, helm --set style
		Values: map[string]string{"image.tag": "1.0", "replicas": "2", "ingress.enabled": "true"},
		// environment tier: nested, with a list and a typed number
		HelmValues: []byte(`{"image":{"tag":"2.0"},"ingress":{"hosts":["b.example.com","c.example.com"]},"replicas":3}`),
	}
	doc := unmarshalValues(t, mustMerge(t, spec))
	if got := dig(t, doc, "image", "tag"); got != "2.0" {
		t.Errorf("environment must beat the template at the leaf, got %v", got)
	}
	if got := dig(t, doc, "replicas"); got != float64(3) {
		t.Errorf("typed number from the environment tier must survive, got %#v", got)
	}
	if got := dig(t, doc, "ingress", "enabled"); got != true {
		t.Errorf("template bool must survive when not overridden, got %#v", got)
	}
	hosts, ok := dig(t, doc, "ingress", "hosts").([]any)
	if !ok || len(hosts) != 2 || hosts[0] != "b.example.com" || hosts[1] != "c.example.com" {
		t.Errorf("list must survive intact — the whole point of -f; got %#v", dig(t, doc, "ingress", "hosts"))
	}
}

func TestMergeReleaseValues_TemplateDottedPathsBecomeNested(t *testing.T) {
	doc := unmarshalValues(t, mustMerge(t, &sdpv1alpha1.ReleaseSpec{
		Values: map[string]string{"a.b.c": "x", "a.b.d": "y", "top": "z"},
	}))
	// Nested layout, not dotted keys.
	if got := dig(t, doc, "a", "b", "c"); got != "x" {
		t.Errorf("a.b.c must nest, got %#v", got)
	}
	if got := dig(t, doc, "a", "b", "d"); got != "y" {
		t.Errorf("a.b.d must nest, got %#v", got)
	}
	if got := dig(t, doc, "top"); got != "z" {
		t.Errorf("top must stay top-level, got %#v", got)
	}
	for k := range doc {
		if strings.Contains(k, ".") {
			t.Errorf("dotted key %q must be expanded, not kept as a literal key", k)
		}
	}
}

func TestMergeReleaseValues_NullRemovesKey(t *testing.T) {
	// Template sets a key; environment removes it with an explicit null.
	doc := unmarshalValues(t, mustMerge(t, &sdpv1alpha1.ReleaseSpec{
		Values:     map[string]string{"ingress.enabled": "true", "keep": "me"},
		HelmValues: []byte(`{"ingress":{"enabled":null}}`),
	}))
	if _, exists := dig(t, doc, "ingress").(map[string]any)["enabled"]; exists {
		t.Errorf("null override must remove the key: %v", doc)
	}
	if got := dig(t, doc, "keep"); got != "me" {
		t.Errorf("sibling key must survive removal, got %#v", got)
	}
}

func TestMergeReleaseValues_ScalarCoercionLikeHelmSet(t *testing.T) {
	// Template values arrive as strings; helm's --set coercion rules apply so
	// a chart's `replicas: {{ .Values.replicas }}` renders a number.
	cases := map[string]any{
		"replicas": float64(3),   // int
		"ratio":    float64(0.5), // float
		"debug":    false,        // bool
		"name":     "v1.0",       // not a number → string (leading v)
		"ver":      "1.0.0",      // multi-dot → string
	}
	in := map[string]string{"replicas": "3", "ratio": "0.5", "debug": "false", "name": "v1.0", "ver": "1.0.0"}
	doc := unmarshalValues(t, mustMerge(t, &sdpv1alpha1.ReleaseSpec{Values: in}))
	for k, want := range cases {
		if got := doc[k]; got != want {
			t.Errorf("%s: want %#v, got %#v", k, want, got)
		}
	}
}

func mustMerge(t *testing.T, spec *sdpv1alpha1.ReleaseSpec) string {
	t.Helper()
	out, err := mergeReleaseValues(spec)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	return out
}

func TestMergeReleaseValues_EmptyAndInvalid(t *testing.T) {
	if out, err := mergeReleaseValues(nil); err != nil || out != "" {
		t.Errorf("nil spec → empty, got %q %v", out, err)
	}
	if out, err := mergeReleaseValues(&sdpv1alpha1.ReleaseSpec{}); err != nil || out != "" {
		t.Errorf("no values → empty (caller omits -f), got %q %v", out, err)
	}
	if _, err := mergeReleaseValues(&sdpv1alpha1.ReleaseSpec{HelmValues: []byte(`{not json`)}); err == nil {
		t.Errorf("invalid HelmValues JSON must fail, not silently deploy without overrides")
	}
}

// ---------- releaseContainer: command shape ----------

func chartReleaseTask(values map[string]string, helm []byte) *sdpv1alpha1.TaskRun {
	return &sdpv1alpha1.TaskRun{Spec: sdpv1alpha1.TaskRunSpec{
		Type: sdpv1alpha1.TaskTypeRelease, TaskName: "deploy",
		ReleaseSpec: &sdpv1alpha1.ReleaseSpec{
			Source: sdpv1alpha1.ReleaseSourceChart,
			Chart:  &sdpv1alpha1.ChartSource{Name: "demo", RepoURL: "https://charts.example.com", Version: "1.0.0"},
			Values: values, HelmValues: helm,
		},
	}}
}

func TestReleaseContainer_UsesSingleValuesFileNotSet(t *testing.T) {
	c := NewJobBuilder().releaseContainer(chartReleaseTask(
		map[string]string{"image.tag": "1.0"}, []byte(`{"image":{"tag":"2.0"}}`)))

	joined := strings.Join(c.Command, " ")
	if strings.Contains(joined, "--set") {
		t.Fatalf("--set must be retired (it outranks -f and would make the template beat the environment):\n%s", joined)
	}
	if !strings.Contains(joined, "-f "+helmValuesFile) {
		t.Errorf("merged values must be passed as a single -f file:\n%s", joined)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	// Decode what the container will hand to helm and pin the semantics.
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(env["SDP_HELM_VALUES"]), &doc); err != nil {
		t.Fatalf("SDP_HELM_VALUES is not YAML: %v", err)
	}
	if tag, _ := doc["image"].(map[string]any)["tag"].(string); tag != "2.0" {
		t.Errorf("merged values must carry the environment tier, got %v", doc)
	}
	if c.Command[0] != "sh" {
		t.Errorf("a values-bearing release must run through a shell preamble to write the file, got %v", c.Command)
	}
}

func TestReleaseContainer_NoValuesRunsHelmDirectly(t *testing.T) {
	c := NewJobBuilder().releaseContainer(chartReleaseTask(nil, nil))
	if c.Command[0] != "helm" {
		t.Errorf("with no values helm should be invoked directly, got %v", c.Command)
	}
	if strings.Contains(strings.Join(c.Command, " "), "-f") {
		t.Errorf("no values → no -f flag:\n%v", c.Command)
	}
}

// ---------- end to end: the real shell preamble + real helm ----------

// TestReleaseContainer_ShellPreambleFeedsRealHelm runs the exact container
// command shape (sh -c preamble && exec "$@" helm ... -f) against a real
// chart with real helm, so the "$@" plumbing and the merge are verified as
// one unit — not just as separate string assertions.
func TestReleaseContainer_ShellPreambleFeedsRealHelm(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	dir := t.TempDir()
	chartDir := filepath.Join(dir, "chart")
	writeProbeChart(t, chartDir)
	valuesFile := filepath.Join(dir, "values.yaml")

	tr := chartReleaseTask(map[string]string{"image.tag": "1.0"}, []byte(`{"image":{"tag":"2.0"},"replicas":3}`))
	c := NewJobBuilder().releaseContainer(tr)

	// Run the container's argv EXACTLY as built (sh -c preamble, then the helm
	// command as "$@"), rewriting only the tokens that must point at the temp
	// dir: the values file path, the chart reference and the helm binary.
	// `upgrade --install` becomes `template` (pure rendering, no cluster
	// needed — `--dry-run` on upgrade still contacts the API server) and the
	// --repo/--version pairs are dropped because a local chart directory
	// cannot be combined with --repo (helm rejects that).
	// argv: sh -c <preamble> sh helm upgrade --install <release> demo --repo U --version V [-f FILE]
	release := sanitizeReleaseName("deploy")
	args := make([]string, 0, len(c.Command))
	for i, a := range c.Command {
		prev := ""
		if i > 0 {
			prev = c.Command[i-1]
		}
		if prev == "--repo" || prev == "--version" || a == "--repo" || a == "--version" {
			continue
		}
		switch {
		case a == helmValuesFile:
			args = append(args, valuesFile)
		case i == 2:
			// The preamble script embeds the path too (printf ... > FILE).
			args = append(args, strings.ReplaceAll(a, helmValuesFile, valuesFile))
		case a == "demo" && prev == release:
			args = append(args, chartDir)
		case a == "helm":
			args = append(args, helm)
		case a == "upgrade":
			args = append(args, "template")
		case a == "--install":
			continue
		default:
			args = append(args, a)
		}
	}

	env := append(os.Environ(), "SDP_HELM_VALUES="+envOf(c)["SDP_HELM_VALUES"], "HOME="+dir)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("preamble + helm template failed: %v\n%s", err, out)
	}
	rendered := string(out)
	// The template renders each value through | quote, so the rendered text
	// reflects the TYPE helm resolved: a number renders as "3" (quoted by the
	// template), a string as its own text. Pin values, not YAML layout.
	for _, want := range []string{`tag: "2.0"`, `replicas: "3"`, `repo: "nginx"`} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered chart must show %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, `tag: "1.0"`) {
		t.Errorf("template tier must not win over environment:\n%s", rendered)
	}
}

func writeProbeChart(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"Chart.yaml":        "apiVersion: v2\nname: probe\nversion: 0.1.0\n",
		"values.yaml":       "replicas: 1\nimage:\n  repository: nginx\n  tag: \"1.25\"\n",
		"templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: probe\ndata:\n  replicas: {{ .Values.replicas | quote }}\n  repo: {{ .Values.image.repository | quote }}\n  tag: {{ .Values.image.tag | quote }}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
