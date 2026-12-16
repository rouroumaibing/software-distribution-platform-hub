package models

import (
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// RunnerInstance is one runner replica identity under a target (RUNNER-IDENTITY-1N-2026-12-16):
// a target (cluster) is the group; every runner process that enrolls with the
// group's enroll token and its own cluster-id gets one row here. Each instance
// carries its own bearer credential — instances never share a credential value,
// so no shared storage (NFS / RWX volume) is needed across replicas.
type RunnerInstance struct {
	common.BaseNoSoftDelete

	// TargetID is the owning target (the group this instance belongs to).
	TargetID uuid.UUID `gorm:"type:uuid;not null;index:idx_runner_instances_target_cluster,unique" json:"targetId"`

	// ClusterID is the instance's self-generated identity (GitLab system_id
	// analogue): derived by the runner at startup and persisted locally, so a
	// restarting replica keeps its identity. Unique per target.
	ClusterID string `gorm:"size:64;not null;index:idx_runner_instances_target_cluster,unique" json:"clusterId"`

	// Credential is the per-instance bearer credential the runner presents on
	// every gateway WS dial and HTTP claim. Never serialized.
	Credential *string `gorm:"size:128;not null;index" json:"-"`

	// CredentialPrev is the rotation grace column (same semantics as the old
	// per-target column): RotateInstanceCredential parks the outgoing value
	// here while the fresh one takes Credential, so an instance that missed
	// the rotation frame can still authenticate until it acks. Never serialized.
	CredentialPrev *string `gorm:"size:128;index" json:"-"`

	// LastHeartbeatAt is the per-instance liveness fact (observed, not
	// user-configurable). The target-level heartbeat stays on targets.
	LastHeartbeatAt *time.Time `json:"lastHeartbeatAt,omitempty"`
}

func (RunnerInstance) TableName() string { return "runner_instances" }
