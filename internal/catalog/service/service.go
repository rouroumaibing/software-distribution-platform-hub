package service

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/cascade"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// ActiveRunCounter reports in-flight runs under a service, so Catalog can
// refuse deletion while a publish is in progress (DELETE-CONTRACT §6.4 #6).
type ActiveRunCounter interface {
	CountActiveByService(serviceID uuid.UUID, phases []string) (int64, error)
	// CountActiveByServiceTx 是同一计数在调用方事务视图上的版本，用于把判定
	// 收进级联删除同一事务（关闭 §1.3 并发插入绕过窗口）。
	CountActiveByServiceTx(tx *gorm.DB, serviceID uuid.UUID, phases []string) (int64, error)
}

// GroupLookup reports whether a service group row exists (D-02 parent-liveness
// guard for Create).
type GroupLookup interface {
	GroupExists(groupID uuid.UUID) (bool, error)
}

// ServiceStore is the persistence surface Catalog needs. An interface
// (same pattern as StageService's StageStore / ComponentService's
// ComponentStore) so the delete guard can be unit-tested without Postgres;
// *repository.ServiceRepository satisfies it as-is.
type ServiceStore interface {
	Create(*models.Service) error
	GetByID(uuid.UUID) (*models.Service, error)
	Update(*models.Service) error
	Delete(uuid.UUID) error
	FindByServiceGroupID(uuid.UUID, common.Pagination) ([]models.Service, int64, error)
	FindByOrg(uuid.UUID, common.Pagination) ([]models.Service, int64, error)
	ListVisible([]uuid.UUID, common.Pagination) ([]models.Service, int64, error)
	OrgID(serviceID uuid.UUID) (uuid.UUID, error)
}

// Catalog is the application service for catalog ServiceNode rows
// (业务服务节点 under a service group). The "Service" in the name is the
// layered-architecture suffix, distinct from the domain ServiceNode type.
type Catalog struct {
	repo        ServiceStore
	runCounter  ActiveRunCounter
	groupLookup GroupLookup
	// cascader 是可选的域内级联删除器（§6.4 #2：删服务 = 同事务级联软删其下全部
	// 组件及组件子资源）。setter 注入原因同 ComponentService：5 处既有测试用
	// 3 参构造；nil 时退回单表软删（脱库单测路径）。
	cascader *cascade.Deleter
}

func NewCatalog(repo ServiceStore, runCounter ActiveRunCounter, groupLookup GroupLookup) *Catalog {
	return &Catalog{repo: repo, runCounter: runCounter, groupLookup: groupLookup}
}

// WithCascade 装配域内级联删除器（main.go 在 DB 就绪后调用）。
func (s *Catalog) WithCascade(d *cascade.Deleter) *Catalog {
	s.cascader = d
	return s
}

// Create validates the referenced service group exists before persisting, so
// a dangling serviceGroupId can never become a row (D-02, aligned with B-15's
// parent-liveness guard).
//
// groupLookup==nil 时退回不校验（兼容脱库/未装配路径，与 Delete 的 runCounter
// 守卫同口径）；ServiceGroupID==uuid.Nil 单独报 400。
func (s *Catalog) Create(svc *models.Service) error {
	if svc.ServiceGroupID == uuid.Nil {
		return common.DomainError(common.KindService, http.StatusBadRequest, 2,
			"serviceGroupId is required")
	}
	if s.groupLookup != nil {
		ok, err := s.groupLookup.GroupExists(svc.ServiceGroupID)
		if err != nil {
			return err
		}
		if !ok {
			return common.DomainError(common.KindService, http.StatusBadRequest, 3,
				"serviceGroupId does not exist")
		}
	}
	return s.repo.Create(svc)
}

func (s *Catalog) Get(id uuid.UUID) (*models.Service, error) { return s.repo.GetByID(id) }

// OrgID resolves the org a service belongs to, for scope re-checks.
func (s *Catalog) OrgID(id uuid.UUID) (uuid.UUID, error) { return s.repo.OrgID(id) }

func (s *Catalog) ListByServiceGroup(groupID uuid.UUID, p common.Pagination) ([]models.Service, int64, error) {
	return s.repo.FindByServiceGroupID(groupID, p)
}

// ListByOrg lists the services under every group an org owns
// (`GET /orgs/:id/services`, CONSOLE-UI-DESIGN.md 附 A N-9).
func (s *Catalog) ListByOrg(orgID uuid.UUID, p common.Pagination) ([]models.Service, int64, error) {
	return s.repo.FindByOrg(orgID, p)
}

// ListVisible lists services in the caller's org scope (nil = all).
func (s *Catalog) ListVisible(orgIDs []uuid.UUID, p common.Pagination) ([]models.Service, int64, error) {
	return s.repo.ListVisible(orgIDs, p)
}

// Update overwrites only the submitted keys (name / description / ownerTeam).
// serviceGroupId is deliberately not writable here: moving a service to
// another group is a cross-org operation that needs its own endpoint with
// target-group liveness and parent-admin checks — a plain PUT must not be
// able to smuggle it past the guard, which only verifies the service's
// current group. An empty submitted name is rejected.
func (s *Catalog) Update(id uuid.UUID, svc *models.Service, present map[string]json.RawMessage) error {
	cur, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	if _, ok := present["name"]; ok && svc.Name == "" {
		return common.DomainError(common.KindService, http.StatusBadRequest, 2,
			"name must not be empty")
	}
	if _, ok := present["name"]; ok {
		cur.Name = svc.Name
	}
	if _, ok := present["description"]; ok {
		cur.Description = svc.Description
	}
	if _, ok := present["ownerTeam"]; ok {
		cur.OwnerTeam = svc.OwnerTeam
	}
	return s.repo.Update(cur)
}

// Delete refuses to drop a service that still has an in-flight run anywhere
// under it (the only hard rule from DELETE-CONTRACT §6.4 #6). Historical runs
// do not block. The rejection carries a structured reasons list for the console.
//
// 子资源处理（§6.4 #2）：装配了 cascader 时走**域内级联** —— 同一事务内先对服务
// 下每个组件执行整套子资源清理（pipeline/stage/template 软删、environment/config/
// binding 硬删、artifact 打清理标记），再软删组件、最后软删服务自身；未装配时退回
// 旧行为（只软删 service，脱库单测路径）。org 层**不**级联（§6.4 表格 #1 拍板）。
//
// 活跃运行判定与级联删除现处于**同一事务**（STATUS §2 #12）：fast-path 即时 409 +
// 级联事务内 guard 复检，并发新起的 run 会被 guard 看到、整事务回滚。
func (s *Catalog) Delete(id uuid.UUID) error {
	if s.runCounter != nil {
		n, err := s.runCounter.CountActiveByService(id, runmodels.ActiveRunPhaseStrings())
		if err != nil {
			return err
		}
		if n > 0 {
			return common.DomainErrorWithReasons(common.KindService, http.StatusConflict, 1,
				"service still has in-progress runs; terminate them before deleting",
				fmt.Sprintf("%d 条运行仍在进行中（Pending/Running/WaitingApproval），请先终止服务下相关组件的运行", n))
		}
	}
	if s.cascader != nil {
		return s.cascader.DeleteServiceSubtree(id, func(tx *gorm.DB) error {
			n, err := s.runCounter.CountActiveByServiceTx(tx, id, runmodels.ActiveRunPhaseStrings())
			if err != nil {
				return err
			}
			if n > 0 {
				return common.DomainErrorWithReasons(common.KindService, http.StatusConflict, 1,
					"service still has in-progress runs; terminate them before deleting",
					fmt.Sprintf("%d 条运行仍在进行中（Pending/Running/WaitingApproval），请先终止服务下相关组件的运行", n))
			}
			return nil
		})
	}
	return s.repo.Delete(id)
}
