// Command protocol-contract checks that the hub-side runnerproto snapshot is
// a faithful projection of the runner repository's api/v1alpha1 wire types.
//
// Source of truth: runner api/v1alpha1. The hub replica intentionally carries
// only wire-facing types; types present only in the runner (CRDs, status
// wrappers, etc.) are ignored. For every type that exists on both sides this
// tool compares struct fields (name, Go type, JSON tag) and string-enum
// constant values. Any divergence fails the check with a non-zero exit code
// unless it is explicitly listed in the asymmetry allowlists below.
//
// The allowlists encode design-intended one-way asymmetries: fields the
// runner fills locally from a wire payload value, and hub-only states that
// never cross the wire. Every entry requires a reason so the exception stays
// auditable. New divergences must be justified here or mirrored into the
// snapshot.
//
// Version pin: the hub snapshot declares the runner commit it was projected
// from in runner.pin (submodule-style). -expect-commit cross-checks the runner
// checkout HEAD against that pin so a stale or wrong checkout fails closed;
// CI reads the pin to select the runner ref instead of following main.
//
// Usage:
//
//	go run ./hack/protocol-contract -runner <path-to-runner-repo>
//
// The runner path defaults to the sibling checkout
// ../software-distribution-platform-runner, which is also the layout used by
// CI (both repos are checked out side by side).
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// runnerOnlyFields: present in runner api/v1alpha1 but intentionally absent
// from the hub snapshot. The runner fills these from other wire payload
// values, so the hub never needs to serialize them.
var runnerOnlyFields = map[string]map[string]string{
	"PipelineRunSpec": {
		"hubRunID":    "runner dispatch/apply_handler.go sets Spec.HubRunID from ApplyPipelineRunPayload.RunID",
		"hubRunToken": "runner dispatch/apply_handler.go sets Spec.HubRunToken from ApplyPipelineRunPayload.RunToken (runner-auth.md §3)",
	},
	"RolloutSpec": {
		"desiredAction":         "runner dispatch/rollout_control_handler.go sets Spec.DesiredAction from RolloutControlPayload.Action",
		"desiredActionOperator": "same handler sets Spec.DesiredActionOperator from RolloutControlPayload.Operator",
	},
}

// hubOnlyConstants: present in the hub snapshot but intentionally absent from
// runner api/v1alpha1. Hub-internal states that never cross the wire.
var hubOnlyConstants = map[string]map[string]string{
	"PipelineRunPhase": {
		"PendingQueue": "O-41 concurrency queue state; promoted to Pending before delivery, runner never sees it",
	},
}

type field struct {
	Name string
	Type string
	Tag  string
}

type typeDef struct {
	Kind      string // "struct" or "string"
	Fields    map[string]field
	Constants []string
}

func exprString(fset *token.FileSet, e ast.Expr) string {
	var b bytes.Buffer
	if err := format.Node(&b, fset, e); err != nil {
		return "?"
	}
	return strings.Join(strings.Fields(b.String()), "")
}

func fieldName(fset *token.FileSet, fld *ast.Field) string {
	if len(fld.Names) > 0 {
		return fld.Names[0].Name
	}
	return exprString(fset, fld.Type)
}

func parseTypes(dir string, skip func(string) bool) (map[string]*typeDef, error) {
	out := map[string]*typeDef{}
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read dir %s: %w", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || skip(name) {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			switch gd.Tok {
			case token.TYPE:
				for _, spec := range gd.Specs {
					ts := spec.(*ast.TypeSpec)
					td := &typeDef{Fields: map[string]field{}}
					switch t := ts.Type.(type) {
					case *ast.StructType:
						td.Kind = "struct"
						for _, fld := range t.Fields.List {
							tag := ""
							if fld.Tag != nil {
								tag = strings.Trim(fld.Tag.Value, "`")
							}
							key := tagJSONName(tag)
							if key == "" || key == "-" {
								key = fieldName(fset, fld)
							}
							td.Fields[key] = field{
								Name: fieldName(fset, fld),
								Type: exprString(fset, fld.Type),
								Tag:  tag,
							}
						}
					case *ast.Ident:
						td.Kind = t.Name
					default:
						continue
					}
					out[ts.Name.Name] = td
				}
			case token.CONST:
				for _, spec := range gd.Specs {
					vs := spec.(*ast.ValueSpec)
					if len(vs.Values) == 0 || vs.Type == nil {
						continue
					}
					typ, ok := vs.Type.(*ast.Ident)
					if !ok {
						continue
					}
					td, ok := out[typ.Name]
					if !ok {
						continue
					}
					for i, val := range vs.Values {
						if i >= len(vs.Names) {
							break
						}
						if lit, ok := val.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							td.Constants = append(td.Constants, strings.Trim(lit.Value, `"`))
						}
					}
				}
			}
		}
	}
	for _, td := range out {
		sort.Strings(td.Constants)
	}
	return out, nil
}

func tagJSONName(tag string) string {
	i := strings.Index(tag, "json:")
	if i < 0 {
		return ""
	}
	rest := tag[i+5:]
	first := strings.Index(rest, `"`)
	if first < 0 {
		return ""
	}
	rest = rest[first+1:]
	last := strings.Index(rest, `"`)
	if last < 0 {
		return ""
	}
	return strings.Split(rest[:last], ",")[0]
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// runnerHead reports the commit a runner checkout is currently at. Empty when
// the path is not a git worktree (fail-closed is handled by the caller).
func runnerHead(repo string) string {
	out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func main() {
	runner := flag.String("runner", "../software-distribution-platform-runner", "path to runner repository checkout")
	pin := flag.String("pin", "hack/protocol-contract/runner.pin", "path to the runner commit pin file")
	flag.Parse()

	// Fail closed: the runner checkout must be exactly the commit the hub
	// snapshot declares. This makes the cross-repo check reproducible instead
	// of depending on whichever ref the runner checkout happens to be at.
	want, err := os.ReadFile(*pin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "protocol pin: cannot read", *pin, "-", err)
		os.Exit(1)
	}
	wantSHA := ""
	for _, line := range strings.Split(string(want), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		wantSHA = line
		break
	}
	if wantSHA == "" {
		fmt.Fprintln(os.Stderr, "protocol pin: no commit found in", *pin)
		os.Exit(1)
	}
	gotSHA := runnerHead(*runner)
	if gotSHA == "" {
		fmt.Fprintln(os.Stderr, "protocol pin: cannot read HEAD of runner checkout at", *runner)
		os.Exit(1)
	}
	if gotSHA != wantSHA {
		fmt.Fprintf(os.Stderr, "protocol pin FAIL: runner checkout HEAD %s != pinned %s\n", gotSHA, wantSHA)
		fmt.Fprintln(os.Stderr, "CI must check out runner at the pinned commit; local runs must match runner.pin")
		os.Exit(1)
	}

	hubDir := "internal/runnerproto"
	runnerDir := filepath.Join(*runner, "api", "v1alpha1")

	skip := func(name string) bool {
		return strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, "zz_generated")
	}
	hubTypes, err := parseTypes(hubDir, skip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "hub parse:", err)
		os.Exit(1)
	}
	runnerTypes, err := parseTypes(runnerDir, skip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "runner parse:", err)
		os.Exit(1)
	}

	var problems []string
	for _, name := range sortedKeys(hubTypes) {
		h := hubTypes[name]
		r, ok := runnerTypes[name]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: missing in runner api/v1alpha1", name))
			continue
		}
		if h.Kind != r.Kind {
			problems = append(problems, fmt.Sprintf("%s: kind mismatch hub=%s runner=%s", name, h.Kind, r.Kind))
			continue
		}
		if h.Kind == "struct" {
			for _, key := range sortedKeys(h.Fields) {
				hf := h.Fields[key]
				rf, ok := r.Fields[key]
				if !ok {
					// Hub sends a field the runner does not know: DisallowUnknownFields
					// on the runner side will reject the frame. Always fatal.
					problems = append(problems, fmt.Sprintf("%s.%s: hub-only field %s (runner will reject)", name, key, hf.Tag))
					continue
				}
				if hf.Name != rf.Name || hf.Type != rf.Type || hf.Tag != rf.Tag {
					problems = append(problems, fmt.Sprintf("%s.%s: hub{%s %s %s} != runner{%s %s %s}",
						name, key, hf.Name, hf.Type, hf.Tag, rf.Name, rf.Type, rf.Tag))
				}
			}
			allow := runnerOnlyFields[name]
			for _, key := range sortedKeys(r.Fields) {
				if _, ok := h.Fields[key]; ok {
					continue
				}
				if reason, ok := allow[key]; ok {
					fmt.Printf("allow %s.%s: %s\n", name, key, reason)
					continue
				}
				problems = append(problems, fmt.Sprintf("%s.%s: runner-only field, hub snapshot stale (json tag %q)", name, key, r.Fields[key].Tag))
			}
		}
		if h.Kind == "string" {
			hSet := map[string]bool{}
			rSet := map[string]bool{}
			for _, c := range h.Constants {
				hSet[c] = true
			}
			for _, c := range r.Constants {
				rSet[c] = true
			}
			allow := hubOnlyConstants[name]
			for c := range hSet {
				if !rSet[c] && allow[c] == "" {
					problems = append(problems, fmt.Sprintf("%s: hub-only constant %q not in runner", name, c))
				}
			}
			for c := range rSet {
				if !hSet[c] {
					problems = append(problems, fmt.Sprintf("%s: runner-only constant %q not in hub snapshot", name, c))
				}
			}
		}
	}

	if len(problems) > 0 {
		fmt.Fprintln(os.Stderr, "protocol contract FAIL:")
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "  -", p)
		}
		fmt.Fprintln(os.Stderr, "runner api/v1alpha1 is the source of truth; mirror changes into internal/runnerproto")
		os.Exit(1)
	}
	fmt.Printf("protocol contract PASS (%d wire types match runner api/v1alpha1)\n", len(hubTypes))
}
