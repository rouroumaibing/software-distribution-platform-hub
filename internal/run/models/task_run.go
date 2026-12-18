package models

import (
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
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
	// UID is the current-generation TaskRun CR's Kubernetes UID. It is the
	// generation identity for rerun: delete+recreate yields a fresh UID, and
	// the reflux path compares a frame's summary UID against this field to
	// reject stale frames from a prior generation. Empty means either a legacy
	// row (pre-0024) or "awaiting the first frame of this generation".
	UID string `gorm:"size:64;not null;default:''" json:"uid"`
	// AwaitingGeneration is set by the rerun endpoint: the outgoing generation
	// has been archived and the row now expects a fresh CR UID. While set, a
	// frame whose UID matches the (archived) outgoing UID is a stale tail frame
	// and is discarded at the ApplyStatus generation gate, before it can write
	// a terminal phase onto the revived run. Cleared on the first new-gen frame.
	AwaitingGeneration bool `gorm:"not null;default:false" json:"awaitingGeneration"`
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
// TaskRun. A rerun re-executes the task, which yields a fresh task-Job UID;
// when the new generation's first frame lands, the previous generation's
// last known state is archived here before task_runs is overwritten with the
// current generation. The live row stays one-per-DAG-node so the
// GetByRunAndTaskName callers, StageProgress aggregation and the three
// FKs (approval / pipeline_approval / rollout_run) are untouched.
type TaskRunAttempt struct {
	ID uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	// The named composite uniqueIndex makes AutoMigrate create the same
	// (task_run_id, uid) constraint as migration 0024 — without it, a fresh
	// DB (AutoMigrate-only path) would accept duplicate generations and
	// clause.OnConflict{DoNothing} would silently insert twice.
	TaskRunID      uuid.UUID              `gorm:"type:uuid;not null;uniqueIndex:idx_task_run_attempts_run_uid" json:"taskRunId"`
	UID            string                 `gorm:"size:64;not null;uniqueIndex:idx_task_run_attempts_run_uid;index" json:"uid"`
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
