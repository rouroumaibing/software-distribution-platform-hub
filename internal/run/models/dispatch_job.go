package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// DispatchJobState enumerates the lifecycle of a durable dispatch record.
type DispatchJobState string

const (
	// DispatchJobPending means the job is queued and awaiting delivery.
	DispatchJobPending DispatchJobState = "pending"
	// DispatchJobDispatching means a delivery attempt is in flight (claimed).
	DispatchJobDispatching DispatchJobState = "dispatching"
	// DispatchJobDispatched means the payload was successfully sent to the Runner.
	DispatchJobDispatched DispatchJobState = "dispatched"
	// DispatchJobFailed means a delivery attempt failed and it is awaiting backoff retry.
	DispatchJobFailed DispatchJobState = "failed"
	// DispatchJobDead means retries are exhausted; the job is retired.
	DispatchJobDead DispatchJobState = "dead"
	// DispatchJobCompleted means a segment's runner Job finished and reported
	// its segment-done frame. Completed rows are terminal: they are not
	// reaped and not re-launched, but keep ExecPodRef for cleanup.
	DispatchJobCompleted DispatchJobState = "completed"
	// DispatchJobHeld means the run is O-41 queued: the job is persisted (with
	// its full payload) but must not be delivered until the run is promoted to
	// Pending. The background sweep flips it back to pending on promotion.
	DispatchJobHeld DispatchJobState = "held"
)

// DispatchJobKind discriminates what Payload carries. Control commands
// (approve / rollout / rerun / cancel) ride the same durable queue as run
// specs so a command landing on a replica that does not hold the target's
// WebSocket is delivered by the connection-owning replica's pump instead of
// failing with ErrRunnerOffline.
type DispatchJobKind string

const (
	// DispatchKindApply is the original kind: a full PipelineRun spec.
	DispatchKindApply DispatchJobKind = "apply"
	// DispatchKindApprove carries an ApproveTaskPayload decision.
	DispatchKindApprove DispatchJobKind = "approve"
	// DispatchKindRollout carries a RolloutControlPayload pause/promote/rollback.
	DispatchKindRollout DispatchJobKind = "rollout"
	// DispatchKindRerun carries a RerunTaskPayload.
	DispatchKindRerun DispatchJobKind = "rerun"
	// DispatchKindCancel carries a CancelPipelineRunPayload.
	DispatchKindCancel DispatchJobKind = "cancel"
)

// ExecKind snapshots the target environment kind an execution Job runs
// against (RUNNER-INHUB design §4). Empty on rows that predate the in-hub
// executor or ride a non-execution control path.
type ExecKind string

const (
	// ExecKindKubernetes launches the Job with kubeconfig material; the
	// container connects to the target cluster itself.
	ExecKindKubernetes ExecKind = "kubernetes"
	// ExecKindVM launches the Job with ssh material; the container connects
	// to the target host itself.
	ExecKindVM ExecKind = "vm"
)

// DispatchJob is the durable record of one attempt to deliver a PipelineRun's
// spec to its target's Runner. Trigger enqueues a pending job instead
// of dispatching inline; a background sweeper (or an immediate redelivery when
// the Runner reconnects) delivers it. This decouples run creation from Runner
// connectivity: a run survives a temporarily-offline target and is delivered
// once the Runner comes back, instead of failing the whole trigger.
type DispatchJob struct {
	ID uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`

	PipelineRunID uuid.UUID `gorm:"type:uuid;not null;index" json:"pipelineRunId"`
	// TargetID is the target environment id (== the Runner's registered target id).
	// (target_id, state, created_at) 复合索引：ListPendingByTarget 的查询形状
	// （ADR-002 §2 决策 B 按查询形状定索引的裁定）。
	TargetID uuid.UUID `gorm:"type:uuid;not null;index;index:idx_dispatch_jobs_target_state_created,priority:1" json:"targetId"`

	// Payload is the exact payload the Runner must receive (apply spec or a
	// control command per Kind), stored so redelivery needs no re-derivation.
	Payload datatypes.JSON `gorm:"type:jsonb;not null" json:"-"`

	// Kind discriminates the payload type; empty/apply rows predate the
	// control-command queue and are always apply payloads.
	Kind DispatchJobKind `gorm:"size:32;not null;default:apply;index" json:"kind"`

	// (state, created_at) 复合索引：pending-delivery 泵的查询形状
	// （WHERE state='pending' ORDER BY created_at，跨副本投递泵）。
	State DispatchJobState `gorm:"size:32;not null;default:pending;index;index:idx_dispatch_jobs_target_state_created,priority:2;index:idx_dispatch_jobs_state_created,priority:1" json:"state"`

	Attempts    int        `gorm:"not null;default:0" json:"attempts"`
	LastError   string     `gorm:"size:512" json:"lastError,omitempty"`
	NextRetryAt *time.Time `json:"nextRetryAt,omitempty"`

	// ExecKind snapshots the target environment kind (kubernetes | vm); the
	// in-hub executor consumes only rows where this is set.
	ExecKind ExecKind `gorm:"size:16" json:"execKind,omitempty"`
	// ExecPodRef locates the execution Job (namespace/name) for reaping and
	// cleanup; empty until the executor launches one.
	ExecPodRef string `gorm:"size:256" json:"execPodRef,omitempty"`

	CreatedAt time.Time `gorm:"index:idx_dispatch_jobs_target_state_created,priority:3;index:idx_dispatch_jobs_state_created,priority:2" json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

func (DispatchJob) TableName() string { return "dispatch_jobs" }
