package service

import (
	"encoding/json"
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

// Update 持久化一次 PUT。body 是「本次请求实际出现的顶层键」集合（由 handler
// 从原始 JSON 解出），Update 只覆盖这些键对应的列，其余一律沿用库中现值。
//
// 为什么不按字段猜：repo.Update 是 Save 全字段覆盖，而 PUT 的调用方从来不是
// 整行——console 拖拽排序只发 {displayOrder}，任务编辑器只发它管理的字段。
// 此前的实现是一张「未提交则保留」的字段清单，清单漏一个字段就等于允许一次
// partial PUT 把该列清空（hub#125 漏了 name，随后又发现 image / scriptPath /
// timeoutSeconds / privileged / resources 同样漏掉——image 被清空的任务下次运行
// 直接 Job invalid）。黑名单天然会漏，改为「present 才覆盖」后不再依赖枚举。
//
// 两条不变量与字段是否 present 无关：stage_id 不可经 body 换绑（与
// stage.Update 的 PipelineID 同一约定）；created_at 是创建时的事实，永不接受 body。
func (s *TaskTemplateService) Update(id uuid.UUID, t *models.PipelineTaskTemplate, present map[string]json.RawMessage) error {
	t.ID = id

	var cur models.PipelineTaskTemplate
	err := s.repo.DB.First(&cur, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err != nil {
		return err
	}

	has := func(key string) bool { _, ok := present[key]; return ok }
	// Start from the stored row so every omitted column keeps its value, then
	// layer only the submitted keys on top.
	merged := cur
	if has("name") {
		merged.Name = t.Name
	}
	if has("type") {
		merged.Type = t.Type
	}
	if has("displayOrder") {
		merged.DisplayOrder = t.DisplayOrder
	}
	if has("image") {
		merged.Image = t.Image
	}
	if has("scriptPath") {
		merged.ScriptPath = t.ScriptPath
	}
	if has("timeoutSeconds") {
		merged.TimeoutSeconds = t.TimeoutSeconds
	}
	if has("privileged") {
		merged.Privileged = t.Privileged
	}
	// JSON columns: a submitted key replaces the value wholesale; a submitted
	// null on a NOT NULL column falls back to the column default so Save
	// cannot trip 23502. Omitted keys keep the stored value (already in merged).
	keepJSON := func(dst *datatypes.JSON, submitted datatypes.JSON, def string) {
		if len(submitted) > 0 {
			*dst = submitted
		} else {
			*dst = datatypes.JSON(def)
		}
	}
	if has("scriptArgs") {
		keepJSON(&merged.ScriptArgs, t.ScriptArgs, "[]")
	}
	if has("command") {
		keepJSON(&merged.Command, t.Command, "[]")
	}
	if has("args") {
		keepJSON(&merged.Args, t.Args, "[]")
	}
	if has("produces") {
		keepJSON(&merged.Produces, t.Produces, "[]")
	}
	if has("consumes") {
		keepJSON(&merged.Consumes, t.Consumes, "[]")
	}
	if has("retryPolicy") {
		keepJSON(&merged.RetryPolicy, t.RetryPolicy, `{"maxRetries":0}`)
	}
	// Nullable JSON columns: an explicit null clears them, which is a legitimate
	// way to unconfigure a Release/Canary/Approval setting.
	if has("releaseConfig") {
		merged.ReleaseConfig = t.ReleaseConfig
	}
	if has("rolloutConfig") {
		merged.RolloutConfig = t.RolloutConfig
	}
	if has("approvalConfig") {
		merged.ApprovalConfig = t.ApprovalConfig
	}
	if has("resources") {
		merged.Resources = t.Resources
	}
	// StageID and CreatedAt are never taken from the body.
	merged.StageID = cur.StageID
	merged.CreatedAt = cur.CreatedAt

	if err := validateTaskType(merged.Type); err != nil {
		return err
	}
	if err := s.rejectFieldsMaskedByEnvType(cur.StageID, &merged); err != nil {
		return err
	}
	if err := s.repo.Update(&merged); err != nil {
		return err
	}
	s.publishVersionForStage(cur.StageID)
	*t = merged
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
