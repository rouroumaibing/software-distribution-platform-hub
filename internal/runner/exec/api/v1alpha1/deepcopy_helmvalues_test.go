package v1alpha1

import (
	"encoding/json"
	"testing"
)

// TestReleaseSpec_DeepCopy_HelmValuesIsIndependent pins the hand-written
// deepcopy branch for HelmValues: json.RawMessage is a byte slice, so a
// shallow *out = *in would alias the copy to the original and let a later
// mutation of one leak into the other.
func TestReleaseSpec_DeepCopy_HelmValuesIsIndependent(t *testing.T) {
	in := &ReleaseSpec{
		Values:     map[string]string{"image.tag": "1.0"},
		HelmValues: json.RawMessage(`{"image":{"tag":"2.0"}}`),
	}
	out := in.DeepCopy()
	if string(out.HelmValues) != string(in.HelmValues) {
		t.Fatalf("copy must carry HelmValues verbatim: %s", out.HelmValues)
	}
	out.HelmValues[0] = '['
	if in.HelmValues[0] != '{' {
		t.Errorf("HelmValues must be deep-copied, not aliased: original mutated to %s", in.HelmValues)
	}
	// Values map must stay independent too (sanity for the branch below it).
	out.Values["image.tag"] = "9.9"
	if in.Values["image.tag"] != "1.0" {
		t.Errorf("Values map must be deep-copied: original mutated to %v", in.Values)
	}
	// Nil HelmValues must stay nil, not become an empty non-nil slice.
	empty := &ReleaseSpec{}
	if empty.DeepCopy().HelmValues != nil {
		t.Errorf("nil HelmValues must copy as nil")
	}
}
