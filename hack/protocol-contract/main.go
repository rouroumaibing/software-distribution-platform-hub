// Command protocol-contract checks that the hub-side runner snapshot is
// a faithful projection of the in-repo exec wire types
// (internal/runner/exec/api/v1, migrated from the runner repo in
// issue #38).
//
// Source of truth: runner api/v1. The hub replica intentionally carries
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
// Version pin: retired with the cross-repo setup (issue #38). Both the
// snapshot and the wire-type source live in this repo, so the check is
// intra-repo and compile/test-locked — no pin or checkout coordination.
//
// Usage:
//
//	go run ./hack/protocol-contract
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
	"path/filepath"
	"sort"
	"strings"
)

// runnerOnlyFields: present in runner api/v1 but intentionally absent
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
// runner api/v1. Hub-internal states that never cross the wire.
var hubOnlyConstants = map[string]map[string]string{
	"PipelineRunPhase": {
		"PendingQueue": "O-41 concurrency queue state; promoted to Pending before delivery, runner never sees it",
	},
}

// deepCopyExempt: structs in the truth dir that deliberately have no
// DeepCopyInto method. Every entry needs a reason.
var deepCopyExempt = map[string]string{}

// refTypePrefixes / refTypeExact: field types whose values share backing
// storage on a plain struct copy, so DeepCopyInto must handle them
// explicitly. Anything else (string / int / bool / enum / value struct) is
// covered by the "*out = *in" line every DeepCopyInto starts with.
var refTypePrefixes = []string{"*", "[]", "map["}
var refTypeExact = map[string]bool{
	"json.RawMessage":             true,
	"metav1.Duration":             true,
	"corev1.ResourceRequirements": true,
}

func isRefType(t string) bool {
	if refTypeExact[t] {
		return true
	}
	for _, p := range refTypePrefixes {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

// parseDeepCopy returns, per type name, the set of struct fields its
// DeepCopyInto body references as in.X / out.X.
func parseDeepCopy(path string) (map[string]map[string]bool, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	out := map[string]map[string]bool{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "DeepCopyInto" || fn.Recv == nil || len(fn.Recv.List) != 1 {
			continue
		}
		star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		id, ok := star.X.(*ast.Ident)
		if !ok {
			continue
		}
		seen := map[string]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && (x.Name == "in" || x.Name == "out") {
				seen[sel.Sel.Name] = true
			}
			return true
		})
		out[id.Name] = seen
	}
	return out, nil
}

// checkDeepCopy verifies the hand-maintained zz_generated.deepcopy.go in the
// truth dir stays in step with the struct declarations:
//   - every struct has a DeepCopyInto (or is listed in deepCopyExempt);
//   - every reference-typed field is touched inside DeepCopyInto (a plain
//     struct copy would alias the backing array / map);
//   - DeepCopyInto references no field the struct no longer declares.
func checkDeepCopy(dir string, types map[string]*typeDef) []string {
	var problems []string
	dc, err := parseDeepCopy(filepath.Join(dir, "zz_generated.deepcopy.go"))
	if err != nil {
		return []string{err.Error()}
	}
	for _, name := range sortedKeys(types) {
		td := types[name]
		if td.Kind != "struct" {
			continue
		}
		touched, has := dc[name]
		if !has {
			if deepCopyExempt[name] == "" {
				problems = append(problems, fmt.Sprintf("%s: no DeepCopyInto (add one to zz_generated.deepcopy.go or list it in deepCopyExempt)", name))
			}
			continue
		}
		for _, key := range sortedKeys(td.Fields) {
			if isRefType(td.Fields[key].Type) && !touched[td.Fields[key].Name] {
				problems = append(problems, fmt.Sprintf("%s.%s: %s is a reference type but DeepCopyInto never touches it (aliasing on copy)", name, td.Fields[key].Name, td.Fields[key].Type))
			}
		}
		declared := map[string]bool{}
		for _, key := range td.Fields {
			declared[key.Name] = true
		}
		for fld := range touched {
			if !declared[fld] {
				problems = append(problems, fmt.Sprintf("%s.DeepCopyInto: references %s, which the struct does not declare", name, fld))
			}
		}
	}
	return problems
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
	// Embedded field: its Go name is the type's own identifier without
	// the package qualifier (metav1.ObjectMeta -> ObjectMeta), which is
	// how DeepCopyInto refers to it (in.ObjectMeta).
	t := exprString(fset, fld.Type)
	if i := strings.LastIndex(t, "."); i >= 0 {
		return t[i+1:]
	}
	return t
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

func main() {
	// issue #38: 协议真源已迁入本仓（internal/runner/exec/api/v1，exec 闭包迁移），
	// 对账由跨仓降级为仓内 —— 不再有 pin / checkout 时序窗口。
	runnerDir := flag.String("truth", "internal/runner/exec/api/v1", "in-repo wire-type source dir")
	flag.Parse()

	hubDir := "internal/runner/hub"

	skip := func(name string) bool {
		return strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, "zz_generated")
	}
	hubTypes, err := parseTypes(hubDir, skip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "hub parse:", err)
		os.Exit(1)
	}
	runnerTypes, err := parseTypes(*runnerDir, skip)
	if err != nil {
		fmt.Fprintln(os.Stderr, "runner parse:", err)
		os.Exit(1)
	}

	var problems []string
	for _, name := range sortedKeys(hubTypes) {
		h := hubTypes[name]
		r, ok := runnerTypes[name]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: missing in runner api/v1", name))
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

	problems = append(problems, checkDeepCopy(*runnerDir, runnerTypes)...)

	if len(problems) > 0 {
		fmt.Fprintln(os.Stderr, "protocol contract FAIL:")
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "  -", p)
		}
		fmt.Fprintln(os.Stderr, "exec api/v1 is the source of truth; mirror changes into internal/runner/hub")
		os.Exit(1)
	}
	fmt.Printf("protocol contract PASS (%d wire types match runner api/v1)\n", len(hubTypes))
}
