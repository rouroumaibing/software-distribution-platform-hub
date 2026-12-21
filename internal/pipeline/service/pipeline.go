package service

import (
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
)

// activePhases are run phases that must block a delete (functional safety,
// DELETE-CONTRACT §2.1 / §6.4 #6): deleting while a run is in flight would
// orphan an in-progress publish. Historical runs (Succeeded/Failed/Cancelled)
// are allowed and simply retain their audit trail.
var activePhases = []string{"Pending", "Running", "WaitingApproval"}

// PipelineRunExistence reports whether a pipeline still has run history, so
// Delete can refuse to drop a definition whose runs must outlive it.
type PipelineRunExistence interface {
	CountByPipeline(pipelineID uuid.UUID) (int64, error)
	CountActiveByPipeline(pipelineID uuid.UUID, phases []string) (int64, error)
}

// PipelineStore is the persistence surface PipelineService needs. Narrow
// interfaces (same pattern as StageStore / ComponentStore / ServiceStore) keep
// the delete guard unit-testable without Postgres;
// *repository.PipelineRepository satisfies it as-is.
type PipelineStore interface {
	Create(*models.Pipeline) error
	GetByID(uuid.UUID) (*models.Pipeline, error)
	Update(*models.Pipeline) error
	Delete(uuid.UUID) error
	FindByComponentID(uuid.UUID, common.Pagination) ([]models.Pipeline, int64, error)
	FindAll(uuid.UUID, string, string, common.Pagination) ([]models.Pipeline, int64, error)
}

// PipelineService manages Pipeline's own metadata (name/kind/description);
// stages and task templates are managed via StageService/TaskTemplateService
// as their own sub-resources, mirroring how ComponentEnvConfig sits alongside
// Component.
type PipelineService struct {
	repo     PipelineStore
	versions VersionPublisher
	runRepo  PipelineRunExistence
}

// NewPipelineService takes a VersionPublisher rather than a bare version repo.
// PipelineService 只能**委托**发布（receiver 接口约束），无法自行拼出
// 一个半截版本；快照组装与版本号自增都归 PipelineVersionService 一家。
func NewPipelineService(repo PipelineStore, versions VersionPublisher, runRepo PipelineRunExistence) *PipelineService {
	return &PipelineService{repo: repo, versions: versions, runRepo: runRepo}
}

func (s *PipelineService) Create(p *models.Pipeline) error {
	if err := normalizeConcurrencyPolicy(p); err != nil {
		return err
	}
	if err := normalizeEnvType(p); err != nil {
		return err
	}
	p.Version = 1
	return s.repo.Create(p)
}

// normalizeEnvType validates the pipeline's environment scope. Empty falls
// back to kubernetes (the only scope that existed before the column did);
// anything other than the two enum values is a 400.
func normalizeEnvType(p *models.Pipeline) error {
	switch p.EnvType {
	case "":
		p.EnvType = models.PipelineEnvTypeKubernetes
	case models.PipelineEnvTypeKubernetes, models.PipelineEnvTypeVM:
	default:
		return common.DomainErrorWithReasons(common.KindPipeline, http.StatusBadRequest, 9,
			"Invalid Environment Type",
			"envType 必须是 kubernetes / vm 之一")
	}
	return nil
}

// normalizeConcurrencyPolicy validates the O-41 same-pipeline concurrency
// policy: empty falls back to 'allow' (legacy behavior); anything other than
// the three enum values is a 400.
func normalizeConcurrencyPolicy(p *models.Pipeline) error {
	switch p.ConcurrencyPolicy {
	case "":
		p.ConcurrencyPolicy = models.ConcurrencyAllow
	case models.ConcurrencyAllow, models.ConcurrencyQueue, models.ConcurrencyForbid:
	default:
		return common.DomainErrorWithReasons(common.KindPipeline, http.StatusBadRequest, 8,
			"Invalid Concurrency Policy",
			"concurrencyPolicy 必须是 allow / queue / forbid 之一")
	}
	return nil
}

func (s *PipelineService) Get(id uuid.UUID) (*models.Pipeline, error) { return s.repo.GetByID(id) }

// GetByID is the liveness-aware read the run trigger routes through (run 触发
// 路径走 pipeline service 校验, 不直读 repo). A missing or soft-deleted
// pipeline returns gorm.ErrRecordNotFound, which the run handler normalizes to
// a 404 via common.AbortWithError — so triggering a dead pipeline is a clean
// 404 instead of a 500.
func (s *PipelineService) GetByID(id uuid.UUID) (*models.Pipeline, error) {
	return s.repo.GetByID(id)
}

func (s *PipelineService) ListByComponent(componentID uuid.UUID, p common.Pagination) ([]models.Pipeline, int64, error) {
	return s.repo.FindByComponentID(componentID, p)
}

// PipelineListOpts carries the optional filters for the global pipeline list.
// An empty value on any field means "no filter on this dimension".
type PipelineListOpts struct {
	ComponentID uuid.UUID
	Kind        string
	Name        string
}

// List returns the cross-component pipeline list (global /pipelines endpoint),
// supporting the filters the console's run center and future ⌘K search need.
func (s *PipelineService) List(opts PipelineListOpts, p common.Pagination) ([]models.Pipeline, int64, error) {
	return s.repo.FindAll(opts.ComponentID, opts.Kind, opts.Name, p)
}

// Update copies only the editable scalar fields onto the existing row,
// preserving immutable identity (ID), audit (CreatedAt, CreatedBy) and the
// owning ComponentID, then republishes the definition snapshot.
//
// 版本号的自增已交给发布方（PipelineVersionService.Publish 是唯一的自增点），
// 从而"版本号变了"与"有对应快照"不可能再各走各的。未装配发布方的退化场景
// （测试 / 最小化装配）仍然原地自增，保持既有行为不静默丢失。
func (s *PipelineService) Update(id uuid.UUID, p *models.Pipeline) error {
	existing, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	existing.Name = p.Name
	existing.Kind = p.Kind
	existing.Description = p.Description
	existing.Params = p.Params
	// EnvType is fixed at creation: a pipeline's environment scope decides
	// which task fields are meaningful, so changing it after tasks exist would
	// silently re-interpret them. A PUT that carries a different value is a
	// client mistake and must be rejected, not silently dropped; an omitted
	// (empty) value keeps the stored one.
	if p.EnvType != "" && p.EnvType != existing.EnvType {
		return common.DomainErrorWithReasons(common.KindPipeline, http.StatusBadRequest, 12,
			"EnvType Is Immutable",
			fmt.Sprintf("envType 创建后不可修改：当前为 %q，收到 %q；如需变更请新建流水线", existing.EnvType, p.EnvType))
	}
	p.EnvType = existing.EnvType
	if err := normalizeConcurrencyPolicy(p); err != nil {
		return err
	}
	existing.ConcurrencyPolicy = p.ConcurrencyPolicy
	if s.versions != nil {
		if err := s.repo.Update(existing); err != nil {
			return err
		}
		return s.versions.Publish(id, p.CreatedBy)
	}
	existing.Version = existing.Version + 1
	return s.repo.Update(existing)
}

// Delete refuses to drop a pipeline that still has an in-flight run. Historical
// runs (Succeeded/Failed/Cancelled) are allowed: they must outlive the
// definition but do not block deletion (DELETE-CONTRACT §2.1 / §6.4 #9). The
// rejection carries a structured reasons list so the console can render exactly
// what is still in progress.
func (s *PipelineService) Delete(id uuid.UUID) error {
	n, err := s.runRepo.CountActiveByPipeline(id, activePhases)
	if err != nil {
		return err
	}
	if n > 0 {
		return common.DomainErrorWithReasons(common.KindPipeline, http.StatusConflict, 1,
			"pipeline still has in-progress runs; terminate them before deleting",
			fmt.Sprintf("%d 条运行仍在进行中（Pending/Running/WaitingApproval），请先终止后再删除", n))
	}
	return s.repo.Delete(id)
}
