package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/hub"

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

// SaveStatus upserts a TaskRun row from a Runner status summary, matched by
// (pipeline_run_id, task_name). On first sight it creates the row (filling
// CRName from the summary); subsequent calls update phase/timing in place.
// The per-run row lock serializes concurrent frames for the same run, so two
// simultaneous summaries cannot both take the create branch and land as
// duplicate (pipeline_run_id, task_name) rows.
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
				UID:           ts.UID,
				Phase:         ts.Phase,
				RetryCount:    int(ts.RetryCount),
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

		// Generation handoff: a frame carrying a non-empty UID that differs
		// from the row's recorded UID is the first frame of a new generation
		// (rerun = delete + recreate TaskRun CR ⇒ fresh Kubernetes UID). Archive
		// the outgoing generation's last known state before overwriting the live
		// row. The rerun endpoint already archived the target task (with operator
		// attribution) via MarkAwaitingGeneration; that row is preserved here —
		// ON CONFLICT (task_run_id, uid) DO NOTHING makes this idempotent. This
		// path still matters for downstream tasks, which are rebuilt by the runner
		// without a MarkAwaitingGeneration call of their own.
		// Empty frame UID (old runner) or empty row UID (legacy) skips archiving.
		if ts.UID != "" && existing.UID != "" && ts.UID != existing.UID {
			attempt := models.TaskRunAttempt{
				TaskRunID:      existing.ID,
				UID:            existing.UID,
				Phase:          existing.Phase,
				ExitCode:       existing.ExitCode,
				RetryCount:     existing.RetryCount,
				StartTime:      existing.StartTime,
				CompletionTime: existing.CompletionTime,
				Message:        existing.Message,
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&attempt).Error; err != nil {
				return err
			}
			// A rerun restarts timing: drop the outgoing generation's terminal
			// timestamp so the console's "new attempt" view sees a live row.
			existing.CompletionTime = nil
		}

		existing.CRName = ts.TaskRunRef
		existing.Phase = ts.Phase
		existing.RetryCount = int(ts.RetryCount)
		existing.Message = ts.Message
		if ts.UID != "" {
			// Any frame carrying a UID is from a generation that has materialized
			// its TaskRun CR — clear the awaiting flag so subsequent stale frames
			// with the outgoing UID are no longer expected, and adopt the new UID.
			existing.AwaitingGeneration = false
			existing.UID = ts.UID
		}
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

// MarkAwaitingGeneration prepares a task row for a rerun: it archives the
// outgoing generation (if it has a UID) into task_run_attempts — idempotently
// via ON CONFLICT DO NOTHING — and sets awaiting_generation so the ApplyStatus
// gate can discard any stale tail frames carrying the outgoing UID. Called by
// the rerun endpoint when it revives a terminal run, before the runner rebuilds
// the TaskRun CR. The first new-generation frame clears the flag in SaveStatus.
func (r *TaskRunRepository) MarkAwaitingGeneration(runID uuid.UUID, taskName, operator string) error {
	return r.DB.Transaction(func(tx *gorm.DB) error {
		var tr models.TaskRun
		if err := tx.Where("pipeline_run_id = ? AND task_name = ?", runID, taskName).First(&tr).Error; err != nil {
			return err
		}
		if tr.UID != "" {
			attempt := models.TaskRunAttempt{
				TaskRunID:      tr.ID,
				UID:            tr.UID,
				Phase:          tr.Phase,
				ExitCode:       tr.ExitCode,
				RetryCount:     tr.RetryCount,
				StartTime:      tr.StartTime,
				CompletionTime: tr.CompletionTime,
				Message:        tr.Message,
				Operator:       operator,
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&attempt).Error; err != nil {
				return err
			}
		}
		// Keep UID until the new-gen frame arrives: the ApplyStatus gate needs
		// the outgoing UID to recognize stale tail frames (awaiting=true + UID
		// match ⇒ discard). SaveStatus clears awaiting on the new UID.
		return tx.Model(&models.TaskRun{}).Where("id = ?", tr.ID).
			Update("awaiting_generation", true).Error
	})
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

// AwaitingGenerations returns the task names currently waiting for a new-gen
// frame, mapped to their outgoing (archived) UID. One query per status frame
// (empty for the vast majority of frames) avoids an N+1 lookup inside the
// ApplyStatus generation gate.
func (r *TaskRunRepository) AwaitingGenerations(runID uuid.UUID) (map[string]string, error) {
	var rows []struct {
		TaskName string
		UID      string
	}
	if err := r.DB.Model(&models.TaskRun{}).
		Where("pipeline_run_id = ? AND awaiting_generation = ?", runID, true).
		Select("task_name", "uid").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.TaskName] = row.UID
	}
	return out, nil
}
