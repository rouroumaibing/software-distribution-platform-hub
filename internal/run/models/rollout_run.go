package models

import (
	"time"

	"github.com/google/uuid"
	datatypes "gorm.io/datatypes"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// GetID exposes the primary key to common.EchoCreated, which re-reads the
// persisted row after a write. Models embedding Base get this for free;
// RolloutRun carries a bare ID column, so it declares it explicitly.
func (r RolloutRun) GetID() uuid.UUID { return r.ID }

// RolloutRun records progressive-delivery history for a Deploy-type
// TaskRun, so the console can show how canary weight moved over time.
type RolloutRun struct {
	ID        uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	TaskRunID uuid.UUID `gorm:"type:uuid;not null;uniqueIndex" json:"taskRunId"`
	// PipelineRunID 是灰度快照所属运行，由 repository 从 task_runs 解析后回填。
	// gorm:"-" 不落列：不迁移表结构，只补 List 的返回契约，供 console 发布视图下钻灰度控制台。
	PipelineRunID uuid.UUID `gorm:"-" json:"pipelineRunId,omitempty"`

	WorkloadRef string `gorm:"size:256;not null" json:"workloadRef"`

	Phase            runnerapi.RolloutPhase `gorm:"size:32;not null;default:Progressing" json:"phase"`
	CurrentStepIndex int                    `gorm:"not null;default:0" json:"currentStepIndex"`
	CurrentWeight    int                    `gorm:"not null;default:0" json:"currentWeight"`

	// Decision-state fields the Controller restores after a master failover
	// (hub#120). Without them a new master rebuilds every Controller from a
	// zero canary.Status: an operator hold is silently released on the first
	// tick, the failure counter resets (delaying auto-rollback by up to one
	// threshold), and a timed pause restarts its clock. Written by
	// UpsertSnapshot alongside phase/step/weight; read only by discovery.
	OperatorPaused      bool       `gorm:"not null;default:false" json:"operatorPaused"`
	PauseStartTime      *time.Time `json:"pauseStartTime,omitempty"`
	PauseStepIndex      int        `gorm:"not null;default:0" json:"pauseStepIndex"`
	ConsecutiveFailures int        `gorm:"not null;default:0" json:"consecutiveFailures"`
	// OwnerPodIP is the replica that holds the live Controller (hub#120a).
	// Registration does a compare-and-set on it so two replicas that both
	// believe themselves master inside the lease-TTL window cannot both drive
	// the same rollout; see RolloutRunRepository.ClaimOwnership.
	OwnerPodIP string `gorm:"size:64;not null;default:''" json:"ownerPodIp,omitempty"`

	// StepHistory accumulates the reflux snapshots server-side
	// (RUNNER-REFLUX-SPEC §9 裁定): the runner stays stateless and reports
	// only the current step; the hub appends each snapshot (ts, phase,
	// weight) here so the console can draw the full progression timeline.
	// jsonb array of {"at": RFC3339, "phase": string, "weight": int}.
	StepHistory datatypes.JSON `gorm:"type:jsonb" json:"stepHistory,omitempty"`

	StartTime      *time.Time `json:"startTime,omitempty"`
	CompletionTime *time.Time `json:"completionTime,omitempty"`
}

func (RolloutRun) TableName() string { return "rollout_runs" }

// RolloutSnapshot is the decision-state projection discovery reads back to
// rebuild a Controller after a master failover (hub#120). Phase is carried
// for the terminal filter only; the Controller never restores it (Evaluate
// re-derives the phase from live replica counts on its first tick).
type RolloutSnapshot struct {
	TaskRunID           uuid.UUID
	Phase               runnerapi.RolloutPhase
	CurrentStepIndex    int32
	CurrentWeight       int32
	OperatorPaused      bool
	PauseStartTime      *time.Time
	PauseStepIndex      int32
	ConsecutiveFailures int32
	OwnerPodIP          string
}
