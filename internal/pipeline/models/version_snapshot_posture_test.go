package models

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// hub#106 S3/P1: Privileged and Resources must travel with a version
// snapshot and show up in the diff. Before this, Privileged was dropped by
// BuildSnapshot and Rollback, so rolling back a pipeline silently stripped a
// dind build's privilege — and the diff could not report it.

func TestBuildSnapshot_CarriesPrivilegedAndResources(t *testing.T) {
	p := &Pipeline{}
	p.ID = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	st := PipelineStage{ID: uuid.MustParse("22222222-2222-2222-2222-222222222222"), Name: "构建", Sequence: 1}
	tpl := PipelineTaskTemplate{
		Name:        "dind",
		Type:        "Build",
		Privileged:  true,
		Resources:   datatypes.JSON(`{"requests":{"cpu":"2"},"limits":{"memory":"4Gi"}}`),
		ScriptArgs:  datatypes.JSON(`[]`),
		Command:     datatypes.JSON(`[]`),
		Args:        datatypes.JSON(`[]`),
		Produces:    datatypes.JSON(`[]`),
		Consumes:    datatypes.JSON(`[]`),
		RetryPolicy: datatypes.JSON(`{"maxRetries":0}`),
	}

	snap := BuildSnapshot(p, []PipelineStage{st}, map[uuid.UUID][]PipelineTaskTemplate{st.ID: {tpl}})
	if len(snap.Stages) != 1 || len(snap.Stages[0].Tasks) != 1 {
		t.Fatalf("snapshot shape wrong: %+v", snap)
	}
	got := snap.Stages[0].Tasks[0]
	if !got.Privileged {
		t.Fatal("Privileged must be carried into the snapshot")
	}
	if string(got.Resources) != `{"requests":{"cpu":"2"},"limits":{"memory":"4Gi"}}` {
		t.Fatalf("Resources must be carried into the snapshot verbatim, got %s", got.Resources)
	}
}

func TestDiffSnapshots_ReportsPrivilegedAndResourcesChange(t *testing.T) {
	before := task("dind", 1)
	before.Privileged = false
	before.Resources = json.RawMessage(`{"requests":{"cpu":"1"}}`)

	after := task("dind", 1)
	after.Privileged = true
	after.Resources = json.RawMessage(`{"requests":{"cpu":"2"}}`)

	d := DiffSnapshots(
		snap(stage("构建", 1, "", before)),
		snap(stage("构建", 1, "", after)),
		1, 2, diffNow, diffNow,
	)
	if len(d.Tasks) != 1 {
		t.Fatalf("want 1 task diff, got %+v", d.Tasks)
	}
	fields := map[string]FieldChange{}
	for _, fc := range d.Tasks[0].Fields {
		fields[fc.Field] = fc
	}
	if fc, ok := fields["privileged"]; !ok || fc.From != "0" || fc.To != "1" {
		t.Fatalf("privileged flip must be reported 0→1, got %+v", fc)
	}
	if _, ok := fields["resources"]; !ok {
		t.Fatalf("resources change must be reported, got %+v", d.Tasks[0].Fields)
	}
}

// Resources is a JSON column: key order / whitespace alone is not a change.
func TestDiffSnapshots_IgnoresCosmeticResourcesDifference(t *testing.T) {
	before := task("c", 1)
	before.Resources = json.RawMessage(`{"requests":{"cpu":"1","memory":"1Gi"}}`)
	after := task("c", 1)
	after.Resources = json.RawMessage("{\n  \"requests\": {\"memory\": \"1Gi\", \"cpu\": \"1\"}\n}")

	d := DiffSnapshots(
		snap(stage("构建", 1, "", before)),
		snap(stage("构建", 1, "", after)),
		1, 2, diffNow, diffNow,
	)
	if !d.Identical {
		t.Fatalf("cosmetic resources difference must not count as a change, got %+v", d.Tasks)
	}
}
