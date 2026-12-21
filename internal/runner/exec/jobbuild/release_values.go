package jobbuild

import (
	"fmt"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	sdpv1alpha1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1alpha1"
)

// Release values assembly (environment > template, one -f file).
//
// A Release task carries two value tiers:
//
//   - ReleaseSpec.Values: the task template's own values, a flat map keyed
//     by helm-style dotted paths (image.tag) — the historical --set shape.
//   - ReleaseSpec.HelmValues: the environment's structured overrides as a
//     nested JSON document (lists, typed numbers and null removals intact).
//
// helm's --set outranks -f, so feeding the two tiers through different
// channels would make the template win over the environment. Both tiers are
// therefore merged here into ONE nested document and handed to helm as a
// single -f values file; the environment tier wins on conflict, and helm
// overlays the result onto the chart's own values.yaml.

// helmValuesFile is the path inside the release container the merged values
// are written to before helm runs.
const helmValuesFile = "/tmp/sdp-values.yaml"

// mergeReleaseValues folds the flat Values tier into a nested document,
// overlays HelmValues on top, and returns the result as YAML. An empty result
// (no values at all) yields an empty string so the caller omits -f entirely.
func mergeReleaseValues(spec *sdpv1alpha1.ReleaseSpec) (string, error) {
	if spec == nil {
		return "", nil
	}
	merged := map[string]any{}
	for k, v := range spec.Values {
		setDottedPath(merged, k, helmScalar(v))
	}
	if len(spec.HelmValues) > 0 {
		var env map[string]any
		if err := yaml.Unmarshal(spec.HelmValues, &env); err != nil {
			return "", fmt.Errorf("helmValues: %w", err)
		}
		merged = overlay(merged, env)
	}
	if len(merged) == 0 {
		return "", nil
	}
	out, err := yaml.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("marshal release values: %w", err)
	}
	return string(out), nil
}

// setDottedPath writes value at a helm-style dotted path (a.b.c) into dst,
// creating intermediate maps as needed. A path segment that collides with an
// existing non-map leaf replaces it with a map (helm's --set behaves the same
// way: a later a.b.c overrides a previous scalar a.b).
func setDottedPath(dst map[string]any, path string, value any) {
	segs := strings.Split(path, ".")
	cur := dst
	for i, seg := range segs {
		if i == len(segs)-1 {
			cur[seg] = value
			return
		}
		next, ok := cur[seg].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[seg] = next
		}
		cur = next
	}
}

// helmScalar mirrors helm's --set scalar coercion: a bare token that parses
// as an integer, float or bool becomes that type; "null" removes the key;
// everything else stays a string. Quoted tokens ("true") would stay strings
// under helm — the hub's ${KEY} substitution never emits those, so quotes are
// not special-cased here.
func helmScalar(v string) any {
	switch v {
	case "null", "nil", "~":
		return nil
	case "true":
		return true
	case "false":
		return false
	}
	if i, err := strconv.ParseInt(v, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return v
}

// overlay deep-merges src onto dst (src wins on conflict; a map in src over a
// scalar in dst replaces it; a nil in src deletes the key — the same explicit
// removal semantics the hub's values document uses). dst is not mutated.
func overlay(dst, src map[string]any) map[string]any {
	out := make(map[string]any, len(dst)+len(src))
	for k, v := range dst {
		out[k] = v
	}
	for k, v := range src {
		if v == nil {
			delete(out, k)
			continue
		}
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := out[k].(map[string]any); ok {
				out[k] = overlay(dm, sm)
				continue
			}
		}
		out[k] = v
	}
	return out
}
