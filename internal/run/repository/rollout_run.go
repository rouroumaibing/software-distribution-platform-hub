package repository

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// RolloutRunRepository is read-mostly for progressive-delivery history. Rows
// are normally written by the runner via status sync, but the console needs a
// CRUD surface (P0-1) to view and manage published releases, so Create/Update/
// Delete are exposed through the release service/handler.
type RolloutRunRepository struct{ DB *gorm.DB }

func NewRolloutRunRepository(db *gorm.DB) *RolloutRunRepository {
	return &RolloutRunRepository{DB: db}
}

func (r *RolloutRunRepository) Create(m *models.RolloutRun) error {
	return r.DB.Create(m).Error
}

func (r *RolloutRunRepository) GetByID(id uuid.UUID) (*models.RolloutRun, error) {
	var m models.RolloutRun
	if err := r.DB.First(&m, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

// List returns rollout runs ordered by id desc, with optional filters by owning
// PipelineRun (resolved through task_runs) and by rollout phase set. An empty
// phases slice means no phase filter; a semantic filter key ("succeeded")
// maps to more than one phase, hence a slice. Pagination matches the rest of
// the API via common.Pagination. (STATUS §2 #14: 发布视图 state 筛选后端支持)
func (r *RolloutRunRepository) List(p common.Pagination, pipelineRunID *uuid.UUID, phases []string, orgIDs []uuid.UUID) ([]models.RolloutRun, int64, error) {
	var items []models.RolloutRun
	var total int64
	q := r.DB.Model(&models.RolloutRun{})
	if pipelineRunID != nil {
		q = q.Where("task_run_id IN (SELECT id FROM task_runs WHERE pipeline_run_id = ?)", *pipelineRunID)
	}
	if len(phases) > 0 {
		q = q.Where("phase IN ?", phases)
	}
	// Org visibility scope: a rollout run reaches its owning run through
	// task_runs → pipeline_runs. Callers with an empty org set see nothing;
	// admins (nil orgIDs) are unfiltered.
	if orgIDs != nil {
		if len(orgIDs) == 0 {
			return []models.RolloutRun{}, 0, nil
		}
		q = q.Where(`task_run_id IN (
			SELECT tr.id FROM task_runs tr
			JOIN pipeline_runs pr ON pr.id = tr.pipeline_run_id
			WHERE pr.org_id IN ?)`, orgIDs)
	}
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err := q.Offset(p.Offset()).Limit(p.Limit()).Order("id desc").Find(&items).Error
	if err == nil && len(items) > 0 {
		// 回填所属运行：RolloutRun 自身只存 taskRunId，console 发布列表据此下钻灰度控制台。
		taskIDs := make([]uuid.UUID, len(items))
		for i := range items {
			taskIDs[i] = items[i].TaskRunID
		}
		var links []struct {
			ID            uuid.UUID `gorm:"column:id"`
			PipelineRunID uuid.UUID `gorm:"column:pipeline_run_id"`
		}
		if e := r.DB.Model(&models.TaskRun{}).
			Where("id IN ?", taskIDs).
			Select("id, pipeline_run_id").
			Scan(&links).Error; e == nil {
			byTask := make(map[uuid.UUID]uuid.UUID, len(links))
			for _, l := range links {
				byTask[l.ID] = l.PipelineRunID
			}
			for i := range items {
				items[i].PipelineRunID = byTask[items[i].TaskRunID]
			}
		}
	}
	return items, total, err
}

func (r *RolloutRunRepository) Update(m *models.RolloutRun) error {
	return r.DB.Save(m).Error
}

func (r *RolloutRunRepository) Delete(id uuid.UUID) error {
	return r.DB.Delete(&models.RolloutRun{}, "id = ?", id).Error
}

// UpsertSnapshot persists a runner-reported rollout reflux snapshot
// (RUNNER-REFLUX-SPEC §3): last-write-wins on the task's rollout_runs row,
// appending (at, phase, weight) to step_history so the hub accumulates the
// progression timeline while the runner stays stateless. Best-effort callers
// must not fail status writes when this errors — the error is returned for

// ListTerminalTaskRunIDs returns the task_run_ids that already have a
// terminal rollout snapshot (Healthy / Degraded / Failed / RolledBack). The
// master tick's discovery step uses it to stop re-registering Controllers
// for rollouts that already finished (hub#122): once a Controller reaches a
// terminal phase its entry is retired, and without this filter the very next
// tick would see the still-Succeeded task as a fresh candidate again.
func (r *RolloutRunRepository) ListTerminalTaskRunIDs(taskRunIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(taskRunIDs) == 0 {
		return nil, nil
	}
	var ids []uuid.UUID
	err := r.DB.Model(&models.RolloutRun{}).
		Where("task_run_id IN ? AND phase IN ?", taskRunIDs, []runnerapi.RolloutPhase{
			runnerapi.RolloutHealthy, runnerapi.RolloutDegraded,
			runnerapi.RolloutFailed, runnerapi.RolloutRolledBack,
		}).
		Pluck("task_run_id", &ids).Error
	return ids, err
}

// logging/metrics only.
//
// Overlapping syncs for one task (retry after a slow ack) are serialised with
// a transaction-scoped advisory lock keyed on the task: step_history is a
// read-modify-write on a jsonb column, and the first snapshot for a task
// must not race into two rows.
func (r *RolloutRunRepository) UpsertSnapshot(taskRunID uuid.UUID, ts runnerapi.RolloutStatusSummary, at time.Time) error {
	return r.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockTaskRun(tx, taskRunID); err != nil {
			return err
		}
		var row models.RolloutRun
		err := tx.First(&row, "task_run_id = ?", taskRunID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			row = models.RolloutRun{
				TaskRunID:        taskRunID,
				WorkloadRef:      ts.WorkloadRef,
				Phase:            ts.Phase,
				CurrentStepIndex: ts.CurrentStepIndex,
				CurrentWeight:    ts.CurrentWeight,
				StartTime:        &at,
			}
			// A terminal first frame (e.g. a fast-failing rollout) must stamp
			// completion_time on insert too; otherwise the row reads as never
			// finished even though its phase is terminal.
			if runnerapi.IsRolloutTerminal(ts.Phase) {
				row.CompletionTime = &at
			}
			row.StepHistory = datatypes.JSON([]byte("[]"))
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else {
			row.Phase = ts.Phase
			row.CurrentStepIndex = ts.CurrentStepIndex
			row.CurrentWeight = ts.CurrentWeight
			if ts.WorkloadRef != "" {
				row.WorkloadRef = ts.WorkloadRef
			}
			if runnerapi.IsRolloutTerminal(ts.Phase) && row.CompletionTime == nil {
				row.CompletionTime = &at
			}
			if err := tx.Save(&row).Error; err != nil {
				return err
			}
		}
		// Append snapshot to step_history (jsonb array, only-forward inserts).
		var hist []map[string]any
		if len(row.StepHistory) > 0 {
			_ = json.Unmarshal(row.StepHistory, &hist)
		}
		hist = append(hist, map[string]any{
			"at":     at.Format(time.RFC3339),
			"phase":  string(ts.Phase),
			"weight": ts.CurrentWeight,
		})
		blob, err := json.Marshal(hist)
		if err != nil {
			return err
		}
		return tx.Model(&models.RolloutRun{}).Where("id = ?", row.ID).
			Update("step_history", datatypes.JSON(blob)).Error
	})
}

// lockTaskRun takes a transaction-scoped advisory lock on the task's rollout
// row. The lock is keyed on the UUID's bytes (two int32 halves fed to
// pg_advisory_xact_lock via hashtextextended) and released automatically at
// commit/rollback, so no explicit unlock path exists to forget.
func lockTaskRun(tx *gorm.DB, taskRunID uuid.UUID) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "rollout:"+taskRunID.String()).Error
}

// completion_time is stamped when the rollout reaches a terminal phase
// (runnerapi.IsRolloutTerminal). RollingBack is a transition and must not
// stamp it; RolledBack / Failed are true end states and must (#83).
