package models

import (
	"testing"

	v1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// TestValidTaskTypeCoversDeclaredEnums pins the invariant that the hub-side
// write whitelist covers every task type the wire protocol declares. A new
// enum added to api/v1 without registering it here would make the API reject
// a legitimate type as invalid.
func TestValidTaskTypeCoversDeclaredEnums(t *testing.T) {
	for _, k := range []v1.PipelineTaskType{
		v1.TaskTypeBuild, v1.TaskTypeRelease, v1.TaskTypeApproval, v1.TaskTypeTest,
	} {
		if !ValidTaskType(k) {
			t.Errorf("declared task type %q must pass ValidTaskType", k)
		}
	}
	if ValidTaskType("Deploy") {
		t.Error(`undeclared task type "Deploy" must not pass ValidTaskType`)
	}
}

// TestPendingQueueValue pins the persisted string: pipeline_runs.phase rows
// already carry this value, so it must never change silently.
func TestPendingQueueValue(t *testing.T) {
	if got := string(PipelineRunPendingQueue); got != "PendingQueue" {
		t.Errorf("PipelineRunPendingQueue = %q, want %q", got, "PendingQueue")
	}
}
