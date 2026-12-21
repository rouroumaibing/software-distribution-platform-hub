package models

import (
	"reflect"
	"testing"
)

func TestMergeValuesDeepMergesAndReportsPaths(t *testing.T) {
	defaults := ValuesDoc{
		"image":     map[string]any{"repository": "hub", "tag": "1.0"},
		"replicas":  float64(2),
		"log":       map[string]any{"level": "info"},
		"untouched": "keep",
	}
	overrides := ValuesDoc{
		"image":    map[string]any{"tag": "2.0"},
		"replicas": float64(4),
	}
	merged, paths := MergeValues(defaults, overrides)

	if got := merged["image"].(map[string]any)["tag"]; got != "2.0" {
		t.Errorf("override must win at the leaf: image.tag = %v", got)
	}
	if got := merged["image"].(map[string]any)["repository"]; got != "hub" {
		t.Errorf("sibling leaf must survive a nested override: image.repository = %v", got)
	}
	if got := merged["replicas"].(float64); got != 4 {
		t.Errorf("scalar override must win: replicas = %v", got)
	}
	if got := merged["untouched"]; got != "keep" {
		t.Errorf("unrelated default must be kept: untouched = %v", got)
	}
	wantPaths := map[string]bool{"image.tag": true, "image": true, "replicas": true}
	if len(paths) != len(wantPaths) {
		t.Fatalf("overridden paths = %v, want exactly %d entries", paths, len(wantPaths))
	}
	for _, p := range paths {
		if !wantPaths[p] {
			t.Errorf("unexpected overridden path %q in %v", p, paths)
		}
	}
	// Inputs are never mutated by the merge.
	if got := defaults["image"].(map[string]any)["tag"]; got != "1.0" {
		t.Errorf("defaults must not be mutated: image.tag = %v", got)
	}
}

func TestMergeValuesNilOverrideRemovesKey(t *testing.T) {
	defaults := ValuesDoc{"a": "1", "b": "2"}
	overrides := ValuesDoc{"a": nil}
	merged, paths := MergeValues(defaults, overrides)
	if _, ok := merged["a"]; ok {
		t.Errorf("nil override must remove the key, got %v", merged)
	}
	if got := merged["b"]; got != "2" {
		t.Errorf("unrelated key must survive removal: b = %v", got)
	}
	if len(paths) != 1 || paths[0] != "a" {
		t.Errorf("removed path must still be reported as overridden: %v", paths)
	}
}

func TestMergeValuesEmptyInputs(t *testing.T) {
	merged, paths := MergeValues(nil, nil)
	if len(merged) != 0 || len(paths) != 0 {
		t.Errorf("nil inputs must yield empty doc/paths, got %v / %v", merged, paths)
	}
}

func TestFlattenValuesWalksNestedMapsAndSkipsLists(t *testing.T) {
	doc := ValuesDoc{
		"image":    map[string]any{"tag": "1.0", "pullPolicy": "IfNotPresent"},
		"replicas": float64(3),
		"debug":    true,
		"ports":    []any{"80", "443"},
		"plain":    "v",
	}
	got := FlattenValues(doc)
	want := map[string]string{
		"image.tag":        "1.0",
		"image.pullPolicy": "IfNotPresent",
		"replicas":         "3",
		"debug":            "true",
		"plain":            "v",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("FlattenValues = %v, want %v", got, want)
	}
}

func TestValuesRoundTrip(t *testing.T) {
	doc := ValuesDoc{"a": map[string]any{"b": "c"}, "n": float64(1)}
	raw, err := EncodeValues(doc)
	if err != nil {
		t.Fatalf("EncodeValues: %v", err)
	}
	back, err := DecodeValues(raw)
	if err != nil {
		t.Fatalf("DecodeValues: %v", err)
	}
	if !reflect.DeepEqual(back, doc) {
		t.Errorf("round trip = %v, want %v", back, doc)
	}
	empty, err := DecodeValues(nil)
	if err != nil || len(empty) != 0 {
		t.Errorf("DecodeValues(nil) = %v, %v; want empty doc, nil error", empty, err)
	}
}

func TestSecretRefsRoundTrip(t *testing.T) {
	refs := map[string]SecretRef{"db.password": {Ref: "c1", Secret: "app-db", Key: "password"}}
	raw, err := EncodeSecretRefs(refs)
	if err != nil {
		t.Fatalf("EncodeSecretRefs: %v", err)
	}
	back, err := DecodeSecretRefs(raw)
	if err != nil {
		t.Fatalf("DecodeSecretRefs: %v", err)
	}
	if !reflect.DeepEqual(back, refs) {
		t.Errorf("round trip = %v, want %v", back, refs)
	}
	if string(EncodeSecretRefsMustNil()) != "{}" {
		t.Errorf("nil secret refs must encode as {}")
	}
}

func EncodeSecretRefsMustNil() (raw []byte) {
	b, _ := EncodeSecretRefs(nil)
	return b
}
