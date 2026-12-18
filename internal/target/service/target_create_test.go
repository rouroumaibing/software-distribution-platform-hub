package service

import (
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// A freshly registered target must be dispatchable: nothing in the exec
// model flips a target to online later (there is no agent heartbeat), so a
// Create that left the column default in place would make every new target
// permanently unselectable by PipelineRunService.selectTarget.
func TestPrepareNewTarget_IsOnline(t *testing.T) {
	credRef := "cred-ref"
	in := &models.Target{
		Name:          "t-" + uuid.NewString()[:8],
		EnvType:       "kubernetes",
		AccessMode:    "kubeconfig",
		CredentialRef: &credRef,
	}
	prepareNewTarget(in)
	if in.Status != models.TargetStatusOnline {
		t.Fatalf("prepared target status = %q, want %q", in.Status, models.TargetStatusOnline)
	}
}
