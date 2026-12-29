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
	// DispatchJobDispatched means the execution Job is launched and running.
	DispatchJobDispatched DispatchJobState = "dispatched"
	// DispatchJobFailed means a launch attempt failed and the row awaits backoff retry.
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

// DispatchJobKind discriminates what Payload carries. Only apply exists:
// control commands (approve / rollout / rerun / cancel) are hub-local state
// transitions on the executor track and never ride this queue.
type DispatchJobKind string

const (
	// DispatchKindApply carries a full PipelineRun spec.
	DispatchKindApply DispatchJobKind = "apply"
)

// ExecKind snapshots the target environment kind an execution Job runs
// against. Required: the service boundary rejects a target whose access
// mode and env type do not map onto a kind.
type ExecKind string

const (
	// ExecKindKubernetes launches the Job with kubeconfig material; the
	// container connects to the target cluster itself.
	ExecKindKubernetes ExecKind = "kubernetes"
	// ExecKindVM launches the Job with ssh material; the container connects
	// to the target host itself.
	ExecKindVM ExecKind = "vm"
)

// DispatchJob is the durable record of one execution round of a PipelineRun:
// Trigger enqueues a pending apply row stamped with the target's exec kind, and
// the in-hub executor claims it via CAS and launches one Job per row. This
// decouples run creation from cluster/API-server availability: a row survives a
// hub restart or a failed launch and is re-claimed once the backoff elapses.
type DispatchJob struct {
	ID uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`

	PipelineRunID uuid.UUID `gorm:"type:uuid;not null;index" json:"pipelineRunId"`
	// EnvironmentID is the environment the execution round runs against
	// (hub#117: environments are the sole integration unit; targets retired).
	// (environment_id, state, created_at) 复合索引：按环境定位活跃行的查询形状
	// （ADR-002 §2 决策 B 按查询形状定索引的裁定）。
	EnvironmentID uuid.UUID `gorm:"type:uuid;not null;index;index:idx_dispatch_jobs_env_state_created,priority:1" json:"environmentId"`

	// Payload is the exact apply payload the Job must receive, stored so a
	// re-launch needs no re-derivation.
	Payload datatypes.JSON `gorm:"type:jsonb;not null" json:"-"`

	// Kind discriminates the payload type; apply is the only kind written.
	Kind DispatchJobKind `gorm:"size:32;not null;default:apply;index" json:"kind"`

	// (state, created_at) 复合索引：executor 领取扫描的查询形状
	// （WHERE state IN (pending, failed-due) ORDER BY created_at）。
	State DispatchJobState `gorm:"size:32;not null;default:pending;index;index:idx_dispatch_jobs_env_state_created,priority:2;index:idx_dispatch_jobs_state_created,priority:1" json:"state"`

	Attempts    int        `gorm:"not null;default:0" json:"attempts"`
	LastError   string     `gorm:"size:512" json:"lastError,omitempty"`
	NextRetryAt *time.Time `json:"nextRetryAt,omitempty"`

	// ExecKind snapshots the target environment kind (kubernetes | vm); the
	// in-hub executor consumes only rows where this is set.
	ExecKind ExecKind `gorm:"size:16" json:"execKind,omitempty"`
	// ExecPodRef locates the execution Job (namespace/name) for reaping and
	// cleanup; empty until the executor launches one.
	ExecPodRef string `gorm:"size:256" json:"execPodRef,omitempty"`

	// ClaimedAt is when the executor won the CAS on this row (SQL now(),
	// same clock as CreatedAt). It exists so enqueue→claim latency is a pure
	// in-database subtraction — the T-1 metric (hub issue #39). Empty until
	// the first claim; a re-claimed row keeps its latest claim time.
	ClaimedAt *time.Time `json:"claimedAt,omitempty"`

	CreatedAt time.Time `gorm:"index:idx_dispatch_jobs_env_state_created,priority:3;index:idx_dispatch_jobs_state_created,priority:2" json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

func (DispatchJob) TableName() string { return "dispatch_jobs" }
