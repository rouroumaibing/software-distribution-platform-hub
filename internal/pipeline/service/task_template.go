package service

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/repository"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

type TaskTemplateService struct {
	repo *repository.TaskTemplateRepository
	// stages 提供 EnsureStageExists：任务模板挂在 stage 上，stage 又挂在
	// pipeline 上，所以新建/列举之前要确认整条父链都还在（见 stage.go）。
	stages *StageService
	// versions 是可选的结构变更钩子（C-09）：模板增删改后重新发布定义快照。
	versions VersionPublisher
}

func NewTaskTemplateService(repo *repository.TaskTemplateRepository, stages *StageService) *TaskTemplateService {
	return &TaskTemplateService{repo: repo, stages: stages}
}

// SetVersionPublisher 装配版本快照钩子（main.go 调用）。setter 形式与
// StageService 一致，避免改动既有构造签名。
func (s *TaskTemplateService) SetVersionPublisher(p VersionPublisher) { s.versions = p }

// publishVersionForStage 由 stage 反查 pipeline 后发布快照。尽力而为 —— 理由与
// StageService.publishVersion 相同（结构已落库，把留档失败报成 API 错误等于撒谎）。
func (s *TaskTemplateService) publishVersionForStage(stageID uuid.UUID) {
	if s.versions == nil || s.stages == nil {
		return
	}
	pipelineID, err := s.stages.PipelineIDOf(stageID)
	if err != nil || pipelineID == uuid.Nil {
		return
	}
	if perr := s.versions.Publish(pipelineID, ""); perr != nil {
		applog.Warnf("pipeline: version snapshot failed after task edit pipeline=%s err=%v", pipelineID, perr)
	}
}

// Create 先校验父链存活：否则对一个不存在的 stageId 会撞 FK 报错塌成 500，
// 对已软删 pipeline 下的 stage 则会造出新的孤儿行。
func (s *TaskTemplateService) Create(t *models.PipelineTaskTemplate) error {
	if err := validateTaskType(t.Type); err != nil {
		return err
	}
	if err := s.stages.EnsureStageExists(t.StageID); err != nil {
		return err
	}
	if err := s.rejectFieldsMaskedByEnvType(t.StageID, t); err != nil {
		return err
	}
	if err := s.repo.Create(t); err != nil {
		return err
	}
	s.publishVersionForStage(t.StageID)
	return nil
}

// rejectFieldsMaskedByEnvType refuses task fields that have no meaning on the
// pipeline's environment kind. A vm task runs a shell over ssh on the target
// host: there is no container for an image, no pod security context for
// privileged, and no cluster for a chart/manifest or a canary rollout.
// Storing them would let a user configure something the runtime silently
// ignores, so the save is rejected with the field named.
func (s *TaskTemplateService) rejectFieldsMaskedByEnvType(stageID uuid.UUID, t *models.PipelineTaskTemplate) error {
	envType, err := s.stages.EnvTypeOf(stageID)
	if err != nil {
		return err
	}
	if envType != models.PipelineEnvTypeVM {
		return nil
	}
	var masked []string
	if t.Image != "" {
		masked = append(masked, "image")
	}
	if t.Privileged {
		masked = append(masked, "privileged")
	}
	if len(t.Resources) > 0 && string(t.Resources) != "null" {
		masked = append(masked, "resources")
	}
	if len(t.ReleaseConfig) > 0 && string(t.ReleaseConfig) != "null" {
		masked = append(masked, "releaseConfig")
	}
	if len(t.RolloutConfig) > 0 && string(t.RolloutConfig) != "null" {
		masked = append(masked, "rolloutConfig")
	}
	if len(masked) == 0 {
		return nil
	}
	return common.DomainErrorWithReasons(common.KindPipeline, http.StatusBadRequest, 10,
		"Fields Not Supported On VM Pipeline",
		fmt.Sprintf("主机（vm）流水线的子任务不支持容器 / 编排字段：%s（命令以 shell 在目标机执行，退出码定成败）", strings.Join(masked, ", ")))
}

// validateTaskType rejects a task type outside the declared enum before it is
// persisted. Without this gate any string fits the column, and the runtime
// then drives it through the default (Build) branch while the console shows
// an unknown label — a silent misclassification rather than a failed save.
func validateTaskType(t runnerapi.PipelineTaskType) error {
	if runmodels.ValidTaskType(t) {
		return nil
	}
	return common.DomainErrorWithReasons(common.KindPipeline, http.StatusBadRequest, 11,
		"Invalid Task Type",
		fmt.Sprintf("type 必须是 Build / Release / Approval / Test 之一，收到 %q", string(t)))
}

func (s *TaskTemplateService) ListByStage(stageID uuid.UUID) ([]models.PipelineTaskTemplate, error) {
	if err := s.stages.EnsureStageExists(stageID); err != nil {
		return nil, err
	}
	return s.repo.ListByStageID(stageID)
}

// Get returns the stored row so handlers can echo the persisted state after a
// write instead of the bound request body (which carries a zero ID and
// whatever the client sent, not what the database kept).
func (s *TaskTemplateService) Get(id uuid.UUID) (*models.PipelineTaskTemplate, error) {
	var t models.PipelineTaskTemplate
	if err := s.repo.DB.First(&t, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &t, nil
}

// Update 走的是 Save 全字段更新，而前端任务编辑器只提交它管理的字段
// （Build 任务不会带 scriptArgs / retryPolicy / stageId）。这里：
//  1. 未提交的 NOT NULL JSON 列用库里的现值补齐，避免写 NULL 触发 23502；
//  2. stage_id 不允许经 body 换绑（与 stage.Update 的 PipelineID 同一约定），
//     否则编辑一次任务就会把 stage_id 写成全零 UUID、任务从阶段上脱钩。
func (s *TaskTemplateService) Update(id uuid.UUID, t *models.PipelineTaskTemplate) error {
	t.ID = id

	var cur models.PipelineTaskTemplate
	err := s.repo.DB.First(&cur, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err != nil {
		return err
	}

	t.StageID = cur.StageID
	// Name follows the same "unset means keep" contract as the JSON columns
	// below: Save writes every column, so a partial PUT that omits name would
	// otherwise blank it — and two blanked names in one stage collide on the
	// (stage_id, name) unique index (hub#125). CreatedAt is a creation-time
	// fact and is never taken from the body.
	if t.Name == "" {
		t.Name = cur.Name
	}
	t.CreatedAt = cur.CreatedAt
	keep := func(dst *datatypes.JSON, curVal datatypes.JSON, def string) {
		if len(*dst) == 0 {
			if len(curVal) > 0 {
				*dst = curVal
			} else {
				*dst = datatypes.JSON(def)
			}
		}
	}
	keep(&t.ScriptArgs, cur.ScriptArgs, "[]")
	keep(&t.Command, cur.Command, "[]")
	keep(&t.Args, cur.Args, "[]")
	keep(&t.Produces, cur.Produces, "[]")
	keep(&t.Consumes, cur.Consumes, "[]")
	keep(&t.RetryPolicy, cur.RetryPolicy, `{"maxRetries":0}`)
	// ReleaseConfig/RolloutConfig/ApprovalConfig 是可空列（无 DB 默认值）：
	// 未提交时保留现值，避免 Save 全字段更新把已配置的值写成 NULL。JSON 结构
	// 体无法区分「显式传 null」与「未提交」，这里保守保留现值。
	if len(t.ReleaseConfig) == 0 {
		t.ReleaseConfig = cur.ReleaseConfig
	}
	if len(t.RolloutConfig) == 0 {
		t.RolloutConfig = cur.RolloutConfig
	}
	if len(t.ApprovalConfig) == 0 {
		t.ApprovalConfig = cur.ApprovalConfig
	}

	// type 与上面的 JSON 列同约定：未提交时保留现值，非空才过白名单。
	// PUT 的调用方不一定提交整行——console 拖拽排序只发 {displayOrder}，
	// 若把漏传当非法值，排序会被 400 整体打断。
	if t.Type == "" {
		t.Type = cur.Type
	}
	if err := validateTaskType(t.Type); err != nil {
		return err
	}
	if err := s.rejectFieldsMaskedByEnvType(cur.StageID, t); err != nil {
		return err
	}
	if err := s.repo.Update(t); err != nil {
		return err
	}
	s.publishVersionForStage(cur.StageID)
	return nil
}

// Delete 同 stage.Delete：不加父存在性校验，保证已软删 pipeline 下残留的任务
// 模板仍能通过 API 清掉。
func (s *TaskTemplateService) Delete(id uuid.UUID) error {
	// 先读 stageID：删除后（软删 scope 生效）就读不到了，而版本发布需要它。
	var stageID uuid.UUID
	if cur, err := s.repo.GetByID(id); err == nil {
		stageID = cur.StageID
	}
	if err := s.repo.Delete(id); err != nil {
		return err
	}
	s.publishVersionForStage(stageID)
	return nil
}
