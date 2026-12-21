package jobbuild

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	sdpv1alpha1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1alpha1"
)

// ---------- Go 层：包装边界 ----------

func TestBuildTask_CommandIsWrappedWithPostflight(t *testing.T) {
	tr := &sdpv1alpha1.TaskRun{Spec: sdpv1alpha1.TaskRunSpec{
		Type: sdpv1alpha1.TaskTypeBuild, ScriptPath: "build/nginx/build.sh", ScriptArgs: []string{"v1.2.3"},
	}}
	b := NewJobBuilder()
	b.HubBaseURL = "https://hub"
	main := b.mainContainer(tr)

	if len(main.Command) != 3 || main.Command[0] != "sh" || main.Command[1] != "-c" {
		t.Fatalf("Build main command = %v, want [sh -c <wrapped>]", main.Command)
	}
	if len(main.Args) != 0 {
		t.Fatalf("Build main args must be folded into the wrapped command, got %v", main.Args)
	}
	script := main.Command[2]
	for _, want := range []string{
		"'sh' 'build/nginx/build.sh' 'v1.2.3'", // user command, single-quoted verbatim
		"rc=$?",                                // user exit code captured
		`[ "$rc" -eq 0 ] || exit "$rc"`,        // non-zero short-circuits before postflight
		"BUILD POSTFLIGHT",                     // postflight present
		"/chart-values",                        // upload target
	} {
		if !strings.Contains(script, want) {
			t.Errorf("wrapped command must contain %q:\n%s", want, script)
		}
	}
	// 用户命令在前、postflight 在后：顺序反了会在构建前校验空目录。
	if strings.Index(script, "'sh' 'build/nginx/build.sh'") > strings.Index(script, "BUILD POSTFLIGHT") {
		t.Errorf("user script must run before the postflight")
	}
}

func TestNonBuildTask_CommandIsNotWrapped(t *testing.T) {
	tr := &sdpv1alpha1.TaskRun{Spec: sdpv1alpha1.TaskRunSpec{
		Type: sdpv1alpha1.TaskTypeTest, ScriptPath: "test.sh",
	}}
	main := NewJobBuilder().mainContainer(tr)
	if len(main.Command) != 2 || main.Command[0] != "sh" || main.Command[1] != "test.sh" {
		t.Fatalf("non-Build main command = %v, want [sh test.sh] untouched", main.Command)
	}
}

func TestShellQuoteJoin_SingleQuotesEverything(t *testing.T) {
	got := shellQuoteJoin([]string{"sh", "a b;rm -rf /"}, []string{"it's", "$HOME"})
	want := `'sh' 'a b;rm -rf /' 'it'\''s' '$HOME'`
	if got != want {
		t.Fatalf("shellQuoteJoin = %s, want %s", got, want)
	}
}

func TestBuildTask_PostflightEnvPresent(t *testing.T) {
	tr := &sdpv1alpha1.TaskRun{Spec: sdpv1alpha1.TaskRunSpec{
		Type: sdpv1alpha1.TaskTypeBuild, Image: "x", HubRunID: "r1", HubRunToken: "t1",
	}}
	b := NewJobBuilder()
	b.HubBaseURL = "https://hub"
	main := b.mainContainer(tr)
	env := map[string]string{}
	for _, e := range main.Env {
		env[e.Name] = e.Value
	}
	for _, name := range buildPostflightEnvNames() {
		if env[name] == "" {
			t.Errorf("postflight env %s missing on Build main container", name)
		}
	}
}

// ---------- 脚本层：用真 tar 跑契约五校验点 ----------

// writeTgz writes a gzipped tar with the given "path → content" entries.
func writeTgz(t *testing.T, path string, entries map[string][]byte) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("tar body %s: %v", name, err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// buildPackage assembles a release package from a spec, letting tests omit
// or corrupt individual parts to hit each contract check.
type pkgSpec struct {
	charts       []string // chart tgz names under charts/ (one entry = one tgz)
	chartEntries map[string][]byte
	images       []string // image tar names under images/
	dropCharts   bool
	dropImages   bool
}

func buildPackage(t *testing.T, dir string, spec pkgSpec) {
	t.Helper()
	outer := map[string][]byte{}
	if !spec.dropCharts {
		for _, c := range spec.charts {
			p := filepath.Join(dir, "_"+c)
			writeTgz(t, p, spec.chartEntries)
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read %s: %v", p, err)
			}
			outer["charts/"+c] = b
		}
	}
	if !spec.dropImages {
		for _, i := range spec.images {
			outer["images/"+i] = []byte("image")
		}
	}
	// Outer archive needs binary entries, so write it via tar directly.
	if spec.images == nil && !spec.dropImages {
		outer["images/"] = nil // directory entry: exercises check 5, not check 2
	}
	writeTgz(t, filepath.Join(dir, "nginx-v0.0.1.tar.gz"), outer)
}

// runPostflight executes the real script under sh with the given env.
func runPostflight(t *testing.T, dir string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", buildPostflightScript)
	cmd.Env = append([]string{
		"SDP_ARTIFACT_DIR=" + dir,
		"SDP_HUB_BASE_URL=", "SDP_RUN_ID=", "SDP_RUN_TOKEN=", // no upload in these tests
		"PATH=" + os.Getenv("PATH"),
	}, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func validChartEntries() map[string][]byte {
	return map[string][]byte{
		"nginx/Chart.yaml":  []byte("apiVersion: v2\nname: nginx\nversion: 0.0.1\n"),
		"nginx/values.yaml": []byte("replicaCount: 1\nimage:\n  repository: nginx\n  tag: 1.25\n"),
	}
}

func TestPostflight_AcceptsValidPackage(t *testing.T) {
	dir := t.TempDir()
	buildPackage(t, dir, pkgSpec{
		charts: []string{"nginx-0.0.1.tgz"}, chartEntries: validChartEntries(),
		images: []string{"nginx-v0.0.1.tar"},
	})
	out, err := runPostflight(t, dir)
	if err != nil {
		t.Fatalf("valid package rejected: %v\n%s", err, out)
	}
	if !strings.Contains(out, "satisfies the release package contract") {
		t.Errorf("expected contract-pass message, got:\n%s", out)
	}
	// 没有 hub 配置 → 上传被跳过而非报错（校验已通过）。
	if !strings.Contains(out, "skipping chart-values upload") {
		t.Errorf("without hub env the upload must be skipped with a notice, got:\n%s", out)
	}
}

func TestPostflight_RejectsEachContractViolation(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(t *testing.T, dir string)
		wantMsg string
	}{
		{"no package", func(t *testing.T, dir string) {}, "expected exactly one *.tar.gz"},
		{"missing charts/", func(t *testing.T, dir string) {
			buildPackage(t, dir, pkgSpec{dropCharts: true, images: []string{"a.tar"}})
		}, "missing the charts/ directory"},
		{"missing images/", func(t *testing.T, dir string) {
			buildPackage(t, dir, pkgSpec{charts: []string{"a.tgz"}, chartEntries: validChartEntries(), dropImages: true})
		}, "missing the images/ directory"},
		{"two chart tgz", func(t *testing.T, dir string) {
			buildPackage(t, dir, pkgSpec{charts: []string{"a.tgz", "b.tgz"}, chartEntries: validChartEntries(), images: []string{"a.tar"}})
		}, "exactly one .tgz, found 2"},
		{"chart missing values.yaml", func(t *testing.T, dir string) {
			e := validChartEntries()
			delete(e, "nginx/values.yaml")
			buildPackage(t, dir, pkgSpec{charts: []string{"a.tgz"}, chartEntries: e, images: []string{"a.tar"}})
		}, "missing nginx/values.yaml"},
		{"chart two top dirs", func(t *testing.T, dir string) {
			e := validChartEntries()
			e["other/Chart.yaml"] = []byte("x")
			buildPackage(t, dir, pkgSpec{charts: []string{"a.tgz"}, chartEntries: e, images: []string{"a.tar"}})
		}, "single top-level directory"},
		{"no image tar", func(t *testing.T, dir string) {
			buildPackage(t, dir, pkgSpec{charts: []string{"a.tgz"}, chartEntries: validChartEntries(), images: nil})
		}, "at least one .tar"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.mutate(t, dir)
			out, err := runPostflight(t, dir)
			if err == nil {
				t.Fatalf("violation %q accepted:\n%s", tc.name, out)
			}
			if !strings.Contains(out, tc.wantMsg) {
				t.Errorf("want message containing %q, got:\n%s", tc.wantMsg, out)
			}
		})
	}
}
