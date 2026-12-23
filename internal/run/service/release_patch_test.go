package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

func rolloutRow() *models.RolloutRun {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &models.RolloutRun{
		ID:               uuid.New(),
		TaskRunID:        uuid.New(),
		WorkloadRef:      "deploy/demo",
		Phase:            runnerapi.RolloutProgressing,
		CurrentStepIndex: 1,
		CurrentWeight:    30,
		StepHistory:      []byte(`[{"at":"2026-01-01T00:00:00Z","phase":"Progressing","weight":10}]`),
		StartTime:        &start,
	}
}

// TestApplyRolloutRunPatch_NilFieldsKeepStoredValues: an omitted field is
// left exactly as loaded — the patch must never zero a column the caller
// did not name.
func TestApplyRolloutRunPatch_NilFieldsKeepStoredValues(t *testing.T) {
	row := rolloutRow()
	before := *row
	if err := applyRolloutRunPatch(row, &RolloutRunPatch{}); err != nil {
		t.Fatalf("empty patch: %v", err)
	}
	if row.WorkloadRef != before.WorkloadRef || row.Phase != before.Phase ||
		row.CurrentStepIndex != before.CurrentStepIndex || row.CurrentWeight != before.CurrentWeight ||
		row.StartTime != before.StartTime || string(row.StepHistory) != string(before.StepHistory) {
		t.Fatalf("empty patch must not mutate the row\nbefore=%+v\nafter=%+v", before, row)
	}
}

// TestApplyRolloutRunPatch_ExplicitZeroOverwrites: a pointer to the zero
// value is an intentional overwrite, distinct from an omitted field.
func TestApplyRolloutRunPatch_ExplicitZeroOverwrites(t *testing.T) {
	row := rolloutRow()
	zero := 0
	empty := ""
	if err := applyRolloutRunPatch(row, &RolloutRunPatch{CurrentWeight: &zero, WorkloadRef: &empty}); err != nil {
		t.Fatalf("zero patch: %v", err)
	}
	if row.CurrentWeight != 0 || row.WorkloadRef != "" {
		t.Fatalf("explicit zero must overwrite, got weight=%d ref=%q", row.CurrentWeight, row.WorkloadRef)
	}
}

// TestApplyRolloutRunPatch_RejectsNonArrayStepHistory: stepHistory is the
// jsonb array the hub appends to; a PUT must not be able to store an object
// or scalar in its place.
func TestApplyRolloutRunPatch_RejectsNonArrayStepHistory(t *testing.T) {
	row := rolloutRow()
	bad := json.RawMessage(`{"at":"x"}`)
	err := applyRolloutRunPatch(row, &RolloutRunPatch{StepHistory: &bad})
	var ae *common.APIError
	if !errors.As(err, &ae) || ae.Code != http.StatusBadRequest {
		t.Fatalf("non-array stepHistory must be 400, got %v", err)
	}
	if string(row.StepHistory) == string(bad) {
		t.Fatalf("rejected stepHistory must not be written to the row")
	}
}

// TestApplyRolloutRunPatch_AcceptsArrayStepHistory: the valid shape lands.
func TestApplyRolloutRunPatch_AcceptsArrayStepHistory(t *testing.T) {
	row := rolloutRow()
	ok := json.RawMessage(`[]`)
	if err := applyRolloutRunPatch(row, &RolloutRunPatch{StepHistory: &ok}); err != nil {
		t.Fatalf("array stepHistory: %v", err)
	}
	if string(row.StepHistory) != "[]" {
		t.Fatalf("array stepHistory must be written, got %s", row.StepHistory)
	}
}

// TestApplyRolloutRunPatch_LeavesIdentityAndJoinKey: the patch type has no
// TaskRunID / ID field, which is the whole point — but pin it, so a future
// "convenience" addition that reintroduces them has to come through here.
func TestApplyRolloutRunPatch_LeavesIdentityAndJoinKey(t *testing.T) {
	row := rolloutRow()
	id, taskID := row.ID, row.TaskRunID
	w := 100
	if err := applyRolloutRunPatch(row, &RolloutRunPatch{CurrentWeight: &w}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if row.ID != id || row.TaskRunID != taskID {
		t.Fatalf("identity/join key must be immutable, got id=%s task=%s", row.ID, row.TaskRunID)
	}
}
