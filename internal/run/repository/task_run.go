package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// TaskRunRepository is read-mostly: rows are written by the sync process
// that consumes status updates relayed from the runner, not by user CRUD.
type TaskRunRepository struct{ DB *gorm.DB }

func NewTaskRunRepository(db *gorm.DB) *TaskRunRepository { return &TaskRunRepository{DB: db} }

func (r *TaskRunRepository) Upsert(t *models.TaskRun) error {
	return r.DB.Save(t).Error
}

func (r *TaskRunRepository) ListByPipelineRunID(pipelineRunID uuid.UUID) ([]models.TaskRun, error) {
	var tasks []models.TaskRun
	err := r.DB.Where("pipeline_run_id = ?", pipelineRunID).Order("created_at asc").Find(&tasks).Error
	return tasks, err
}

// GetByRunAndTaskName returns the single TaskRun row for a DAG node, used by
// the approval gating flow to validate that the targeted task is in fact an
// Approval-type task still awaiting a decision. Returns a gorm not-found
// error when the node isn't part of the run.
func (r *TaskRunRepository) GetByRunAndTaskName(runID uuid.UUID, taskName string) (*models.TaskRun, error) {
	var tr models.TaskRun
	err := r.DB.Where("pipeline_run_id = ? AND task_name = ?", runID, taskName).First(&tr).Error
	return &tr, err
}

// ListSucceededReleaseTasks feeds the master's rollout discovery tick
// (hub#119): every Release-type task row in phase Succeeded, oldest first.
// The caller decides which of them still need a Controller.
func (r *TaskRunRepository) ListSucceededReleaseTasks() ([]models.TaskRun, error) {
	var tasks []models.TaskRun
	err := r.DB.Where("type = ? AND phase = ?", runnerapi.TaskTypeRelease, runnerapi.TaskRunSucceeded).
		Order("created_at asc").Find(&tasks).Error
	return tasks, err
}

// GetRolloutTask resolves a task row by primary key so the rollout terminal
// callback can find its owning run without a process-local index.
func (r *TaskRunRepository) GetRolloutTask(taskRunID uuid.UUID) (*models.TaskRun, error) {
	var tr models.TaskRun
	err := r.DB.First(&tr, "id = ?", taskRunID).Error
	return &tr, err
}

// SaveStatus upserts a TaskRun row from a Runner status summary, matched by
// (pipeline_run_id, task_name). On first sight it creates the row (filling
// CRName from the summary); subsequent calls update phase/timing in place.
// The per-run row lock serializes concurrent frames for the same run, so two
// simultaneous summaries cannot both take the create branch and land as
// duplicate (pipeline_run_id, task_name) rows.
//
// RetryCount is hub-owned: it is bumped by the rerun endpoint and never
// taken from the frame (the exec body has no notion of rerun generations and
// would otherwise reset it to zero on every frame).
func (r *TaskRunRepository) SaveStatus(runID uuid.UUID, ts runnerapi.TaskRunStatusSummary) error {
	return r.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT id FROM pipeline_runs WHERE id = ? FOR UPDATE", runID).Error; err != nil {
			return err
		}
		var existing models.TaskRun
		err := tx.Where("pipeline_run_id = ? AND task_name = ?", runID, ts.Name).First(&existing).Error
		if err != nil {
			tr := models.TaskRun{
				PipelineRunID: runID,
				TaskName:      ts.Name,
				CRName:        ts.TaskRunRef,
				Phase:         ts.Phase,
				Message:       ts.Message,
			}
			if ts.StartTime != nil {
				t := ts.StartTime.Time
				tr.StartTime = &t
			}
			if ts.CompletionTime != nil {
				t := ts.CompletionTime.Time
				tr.CompletionTime = &t
			}
			return tx.Create(&tr).Error
		}

		existing.CRName = ts.TaskRunRef
		existing.Phase = ts.Phase
		existing.Message = ts.Message
		if ts.StartTime != nil {
			t := ts.StartTime.Time
			existing.StartTime = &t
		}
		if ts.CompletionTime != nil {
			t := ts.CompletionTime.Time
			existing.CompletionTime = &t
		}
		return tx.Save(&existing).Error
	})
}

// ListAttempts returns the archived generations of one task node, oldest
// first. Used by the console "execution history" view; the live row is never
// part of this list (it is the current state, returned by the normal endpoints).
func (r *TaskRunRepository) ListAttempts(taskRunID uuid.UUID) ([]models.TaskRunAttempt, error) {
	var out []models.TaskRunAttempt
	err := r.DB.Where("task_run_id = ?", taskRunID).Order("created_at asc").Find(&out).Error
	return out, err
}

// ArchiveAttempt snapshots the current state of a task row into
// task_run_attempts before a rerun resets it. Idempotent on
// (task_run_id, dispatch_job_id): a rerun closure that revisits the same row
// does not insert a second copy.
func (r *TaskRunRepository) ArchiveAttempt(tr *models.TaskRun, dispatchJobID, operator string) error {
	attempt := models.TaskRunAttempt{
		TaskRunID:      tr.ID,
		DispatchJobID:  dispatchJobID,
		Phase:          tr.Phase,
		ExitCode:       tr.ExitCode,
		RetryCount:     tr.RetryCount,
		StartTime:      tr.StartTime,
		CompletionTime: tr.CompletionTime,
		Message:        tr.Message,
		Operator:       operator,
	}
	return r.DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&attempt).Error
}

// CancelActive marks every Pending or Running task of a run as Cancelled.
// Tasks that already reached a terminal phase keep their outcome: a task
// that succeeded before the cancel did succeed. Returns the number of rows
// moved so the caller can tell a cancel that cut into in-flight work from
// one that landed after every task had settled.
func (r *TaskRunRepository) CancelActive(runID uuid.UUID, operator string) (int64, error) {
	res := r.DB.Model(&models.TaskRun{}).
		Where("pipeline_run_id = ? AND phase IN ?", runID, []string{
			string(runnerapi.TaskRunPending), string(runnerapi.TaskRunRunning),
		}).
		Updates(map[string]any{
			"phase":   runnerapi.TaskRunCancelled,
			"message": "cancelled by " + operator,
		})
	return res.RowsAffected, res.Error
}
