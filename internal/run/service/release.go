package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	datatypes "gorm.io/datatypes"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
)

// ReleaseService exposes CRUD over progressive-delivery history (RolloutRun
// rows) so the console's release view can list / inspect / roll back published
// versions instead of aggregating from runs on the frontend (P0-1).
type ReleaseService struct {
	repo *repository.RolloutRunRepository
}

func NewReleaseService(repo *repository.RolloutRunRepository) *ReleaseService {
	return &ReleaseService{repo: repo}
}

// Create records a rollout run. A task owns at most one rollout_runs row
// (the runner's status sync upserts by task), so a second row for the same
// task is rejected as a conflict rather than stored as a duplicate.
func (s *ReleaseService) Create(m *models.RolloutRun) error {
	if err := s.repo.Create(m); err != nil {
		if common.IsUniqueViolation(err) {
			return common.DomainErrorWithReasons(common.KindRun, http.StatusConflict, 5,
				"Rollout run already exists for this task",
				fmt.Sprintf("taskRunId %s already has a rollout run", m.TaskRunID))
		}
		return err
	}
	return nil
}

func (s *ReleaseService) Get(id uuid.UUID) (*models.RolloutRun, error) { return s.repo.GetByID(id) }

// List supports the console release-view filters (STATUS §2 #14):
//   - pipelineRunID: 仅该运行的发布（原能力保留）
//   - state:         语义键 all/running/paused/succeeded → RolloutPhase
//     （releases 是全局资源，无组件作用域；"paused" 即 RolloutPhase=Paused）
func (s *ReleaseService) List(p common.Pagination, pipelineRunID *uuid.UUID, state string, orgIDs []uuid.UUID) ([]models.RolloutRun, int64, error) {
	phases, err := mapReleaseState(state)
	if err != nil {
		return nil, 0, err
	}
	return s.repo.List(p, pipelineRunID, phases, orgIDs)
}

// mapReleaseState 把发布视图的语义筛选键映射为 RolloutRun.Phase 集合。空/"all"
// 表示不过滤。"succeeded" 覆盖所有「已结束且结果可接受」的终态（Healthy /
// RolledBack，口径与 runnerapi.RolloutSucceeded 一致）；Degraded / Failed
// 归 "failed"。非法键返回错误，由 handler 转 400（不静默放过）。
func mapReleaseState(state string) ([]string, error) {
	switch state {
	case "", "all":
		return nil, nil
	case "running": // 进行中（含回退中的过渡态）
		return []string{
			string(runnerapi.RolloutProgressing),
			string(runnerapi.RolloutRollingBack),
		}, nil
	case "paused": // 已暂停
		return []string{string(runnerapi.RolloutPaused)}, nil
	case "succeeded": // 成功
		var ok []string
		for _, p := range runnerapi.AllRolloutPhases() {
			if runnerapi.RolloutSucceeded(p) {
				ok = append(ok, string(p))
			}
		}
		return ok, nil
	case "failed": // 失败（健康检查过阈值未自动回退 / 部分失败）
		return []string{
			string(runnerapi.RolloutDegraded),
			string(runnerapi.RolloutFailed),
		}, nil
	default:
		return nil, fmt.Errorf("invalid release state %q: want one of all|running|paused|succeeded|failed", state)
	}
}

// RolloutRunPatch is the editable field set of a rollout run (the PUT body
// after whitelist binding). Every field is a pointer: nil = keep the stored
// value. There is deliberately no TaskRunID — it is the key the runner's
// status sync upserts by, and must never move under a row.
type RolloutRunPatch struct {
	WorkloadRef      *string
	Phase            *runnerapi.RolloutPhase
	CurrentStepIndex *int
	CurrentWeight    *int
	StepHistory      *json.RawMessage
	StartTime        *time.Time
	CompletionTime   *time.Time
}

// ApplyPatch loads the row, copies only the fields present in the patch onto
// it, and persists. TaskRunID, ID and the gorm:"-" PipelineRunID are never
// touched: the row's identity and its runner-side join key are immutable
// through this path.
func (s *ReleaseService) ApplyPatch(id uuid.UUID, p *RolloutRunPatch) (*models.RolloutRun, error) {
	existing, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	if err := applyRolloutRunPatch(existing, p); err != nil {
		return nil, err
	}
	if err := s.repo.Update(existing); err != nil {
		return nil, err
	}
	return existing, nil
}

// applyRolloutRunPatch is the pure field-copy half of ApplyPatch (split out
// so the whitelist contract is unit-testable without a database). It mutates
// only the fields the patch names; everything else on the row is left as
// loaded.
func applyRolloutRunPatch(existing *models.RolloutRun, p *RolloutRunPatch) error {
	if p.WorkloadRef != nil {
		existing.WorkloadRef = *p.WorkloadRef
	}
	if p.Phase != nil {
		existing.Phase = *p.Phase
	}
	if p.CurrentStepIndex != nil {
		existing.CurrentStepIndex = *p.CurrentStepIndex
	}
	if p.CurrentWeight != nil {
		existing.CurrentWeight = *p.CurrentWeight
	}
	if p.StepHistory != nil {
		// stepHistory is a jsonb array the hub appends to; reject anything
		// that is not an array so a PUT cannot corrupt the column shape the
		// console's progression timeline reads.
		var probe []json.RawMessage
		if err := json.Unmarshal(*p.StepHistory, &probe); err != nil {
			return common.DomainErrorWithReasons(common.KindRun, http.StatusBadRequest, 6,
				"Invalid stepHistory",
				"stepHistory must be a JSON array of {at, phase, weight} entries")
		}
		existing.StepHistory = datatypes.JSON(*p.StepHistory)
	}
	if p.StartTime != nil {
		existing.StartTime = p.StartTime
	}
	if p.CompletionTime != nil {
		existing.CompletionTime = p.CompletionTime
	}
	return nil
}

func (s *ReleaseService) Delete(id uuid.UUID) error { return s.repo.Delete(id) }
