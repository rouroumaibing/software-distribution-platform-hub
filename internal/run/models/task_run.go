package models

import (
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// TaskRun is the hub-side persisted record of one DAG node execution — one
// row per DAG node per PipelineRun, mirroring the task Job the exec body
// creates in the target cluster. Managed entirely through its parent
// PipelineRun's service, no standalone CRUD API.
type TaskRun struct {
	ID             uuid.UUID  `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	PipelineRunID  uuid.UUID  `gorm:"type:uuid;not null;index" json:"pipelineRunId"`
	TaskTemplateID *uuid.UUID `gorm:"type:uuid" json:"taskTemplateId,omitempty"`
	CRName         string     `gorm:"size:256;not null" json:"crName"`

	TaskName string `gorm:"size:128;not null" json:"taskName"`
	// StageName is a DENORMALIZED SNAPSHOT of the stage this task ran in at
	// trigger time. It is NOT a foreign key to pipeline_stages and MUST NOT be
	// treated as one: a PipelineRun outlives the (versioned) definition it was
	// built from, so the authoritative stage is always recovered via
	// TaskTemplateID -> PipelineTaskTemplate.StageID. Keep this field for fast
	// per-stage queries / console grouping only.
	StageName string `gorm:"size:128;not null;index" json:"stageName"`

	Type  runnerapi.PipelineTaskType `gorm:"size:32;not null" json:"type"`
	Phase runnerapi.TaskRunPhase     `gorm:"size:32;not null;default:Pending" json:"phase"`

	RetryCount int    `gorm:"not null;default:0" json:"retryCount"`
	ExitCode   *int32 `json:"exitCode,omitempty"`

	StartTime      *time.Time `json:"startTime,omitempty"`
	CompletionTime *time.Time `json:"completionTime,omitempty"`
	LogsRef        string     `gorm:"size:512" json:"logsRef,omitempty"`
	Message        string     `json:"message,omitempty"`

	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

func (TaskRun) TableName() string { return "task_runs" }

// TaskRunAttempt is the immutable history snapshot of one generation of a
// TaskRun. A rerun archives the task's current row here (with the segment
// that produced it) before resetting the live row for the new segment. The
// live row stays one-per-DAG-node so the GetByRunAndTaskName callers,
// StageProgress aggregation and the three FKs (approval / pipeline_approval /
// rollout_run) are untouched.
type TaskRunAttempt struct {
	ID uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	// The named composite uniqueIndex makes AutoMigrate create the same
	// (task_run_id, dispatch_job_id) constraint a migration would — without
	// it, a fresh DB (AutoMigrate-only path) would accept duplicate
	// generations and clause.OnConflict{DoNothing} would silently insert
	// twice.
	TaskRunID      uuid.UUID              `gorm:"type:uuid;not null;uniqueIndex:idx_task_run_attempts_run_segment" json:"taskRunId"`
	DispatchJobID  string                 `gorm:"size:64;not null;uniqueIndex:idx_task_run_attempts_run_segment;index" json:"dispatchJobId"`
	Phase          runnerapi.TaskRunPhase `gorm:"size:32;not null" json:"phase"`
	ExitCode       *int32                 `json:"exitCode,omitempty"`
	RetryCount     int                    `gorm:"not null;default:0" json:"retryCount"`
	StartTime      *time.Time             `json:"startTime,omitempty"`
	CompletionTime *time.Time             `json:"completionTime,omitempty"`
	Message        string                 `json:"message,omitempty"`
	Operator       string                 `gorm:"size:128" json:"operator,omitempty"`
	CreatedAt      time.Time              `json:"createdAt"`
}

func (TaskRunAttempt) TableName() string { return "task_run_attempts" }
