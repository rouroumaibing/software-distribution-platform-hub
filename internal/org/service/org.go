package service

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
)

// OrgStore is the narrow persistence surface OrgService needs. Extracted from
// the concrete *repository.OrgRepository so the delete guard (default org is
// immutable) can be unit-tested with a stub, mirroring PlatformBindingStore in
// the permission package. *repository.OrgRepository satisfies it unchanged.
type OrgStore interface {
	Create(o *models.Org) error
	GetByID(id uuid.UUID) (*models.Org, error)
	List(p common.Pagination, scopes ...func(*gorm.DB) *gorm.DB) ([]models.Org, int64, error)
	Update(o *models.Org) error
	Delete(id uuid.UUID) error
}

// builtinAdminGroup is the bootstrap admin group path (mirrors the directory
// handler's builtinAdminGroupPath). The bootstrap admin's org membership is
// seeded on this group path — the same subject the seeded platform binding
// uses — so no Keycloak round-trip is needed at boot.
const builtinAdminGroup = "/admin"

// OrgService satisfies common.CRUDService[models.Org]. The org dimension is a
// hub resource: the orgs table is the single source of truth, and the
// "subject ↔ org" relations live in org_members (via memberStore). Keycloak is
// identity-only — no carrier groups, no org_admin attribute sync.
// ServiceGroupCounter reports how many service groups still hang off an org,
// so Delete can refuse while the org is not empty (main.go wires the
// ServiceGroupRepository; a narrow interface keeps org from importing catalog).
type ServiceGroupCounter interface {
	CountByOrg(orgID uuid.UUID) (int64, error)
}

type OrgService struct {
	orgRepo OrgStore
	// memberStore seeds the bootstrap admin membership on the default org.
	// Nil in tests that don't care about memberships.
	memberStore MemberStore
	// groupCounter guards Delete against orphaning service groups. Nil in
	// tests that don't exercise the guard.
	groupCounter ServiceGroupCounter
}

func NewOrgService(orgRepo OrgStore, memberStore MemberStore) *OrgService {
	return &OrgService{orgRepo: orgRepo, memberStore: memberStore}
}

// WithServiceGroupCounter installs the not-empty guard on Delete (main.go
// wiring after the catalog repository is built).
func (s *OrgService) WithServiceGroupCounter(c ServiceGroupCounter) *OrgService {
	s.groupCounter = c
	return s
}

// Create persists an Org row (ACCESS-CONTROL §3.2). Service groups are not
// created here: a group is an independent resource the user creates under an
// org (shared/features/service-group.md §0).
func (s *OrgService) Create(o *models.Org) error {
	return s.orgRepo.Create(o)
}

// Exists reports whether an org row exists.
func (s *OrgService) Exists(id uuid.UUID) (bool, error) {
	_, err := s.orgRepo.GetByID(id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return false, err
}

// ListVisible is List restricted to the caller's org scope (nil = all).
func (s *OrgService) ListVisible(orgIDs []uuid.UUID, p common.Pagination) ([]models.Org, int64, error) {
	if orgIDs == nil {
		return s.List(p)
	}
	if len(orgIDs) == 0 {
		return []models.Org{}, 0, nil
	}
	return s.orgRepo.List(p, func(db *gorm.DB) *gorm.DB {
		return db.Where("id IN ?", orgIDs)
	})
}

// NamesByIDs resolves org display names for denormalized envelopes.
func (s *OrgService) NamesByIDs(ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := make(map[uuid.UUID]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, _, err := s.orgRepo.List(common.Pagination{Page: 1, PageSize: len(ids)}, func(db *gorm.DB) *gorm.DB {
		return db.Where("id IN ?", ids)
	})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.ID] = r.Name
	}
	return out, nil
}

// EnsureDefaultOrgWithAdmin is the startup orchestration (ACCESS-CONTROL §2.2):
// it guarantees a default org exists with the bootstrap admin registered as
// its administrator. The admin is recorded as a **group membership** on the
// bootstrap admin group path (`/admin`) with role admin. Idempotent: an
// existing org is reconciled rather than recreated, and the membership row is
// upserted.
func (s *OrgService) EnsureDefaultOrgWithAdmin(adminUsername string) error {
	// The default-org anchor is the org whose slug matches DefaultOrg() —
	// resolved by slug, never by positional orgs[0]: List carries no ordering
	// guarantee, so an arbitrary org could otherwise act as the default.
	slug := models.DefaultOrg().Slug
	orgs, _, err := s.orgRepo.List(common.Pagination{Page: 1, PageSize: 1}, func(db *gorm.DB) *gorm.DB {
		return db.Where("slug = ?", slug)
	})
	if err != nil {
		return err
	}
	var def *models.Org
	if len(orgs) == 0 {
		def = models.DefaultOrg()
		if err := def.SetOrgManager(adminUsername); err != nil {
			return err
		}
		if err := s.Create(def); err != nil {
			return err
		}
	} else {
		def = &orgs[0]
	}
	if s.memberStore != nil {
		if err := s.memberStore.Upsert(&models.OrgMember{
			SubjectType: models.OrgSubjectGroup,
			SubjectID:   builtinAdminGroup,
			OrgID:       &def.ID,
			Role:        models.OrgMemberRoleAdmin,
		}); err != nil {
			return fmt.Errorf("org: seed default-org admin membership: %w", err)
		}
		// All-org scope anchor (ORG-ALL-SCOPE §3): the bootstrap admin group
		// holds admin in *every* organization — org_id NULL is the wildcard,
		// expanded at authorization time so orgs created later are covered
		// without another seed. Idempotent via the same Upsert reconciliation.
		if err := s.memberStore.Upsert(&models.OrgMember{
			SubjectType: models.OrgSubjectGroup,
			SubjectID:   builtinAdminGroup,
			OrgID:       nil,
			Role:        models.OrgMemberRoleAdmin,
		}); err != nil {
			return fmt.Errorf("org: seed all-org admin membership: %w", err)
		}
	}
	return nil
}

func (s *OrgService) Get(id uuid.UUID) (*models.Org, error) { return s.orgRepo.GetByID(id) }

// List 读时自举：组织列表为空时就地补插默认组织后重新查询，首次使用页面不为空。
// 并发下重复插入会被 slug 唯一索引挡住，重查即可。
func (s *OrgService) List(p common.Pagination) ([]models.Org, int64, error) {
	orgs, total, err := s.orgRepo.List(p)
	if err != nil {
		return nil, 0, err
	}
	if total > 0 {
		return orgs, total, nil
	}
	def := models.DefaultOrg()
	if createErr := s.Create(def); createErr != nil {
		// 唯一索引冲突等场景：另一个请求已在补插，直接回落到重查。
		logger.Warnf("org: seed default org skipped: %v", createErr)
	}
	return s.orgRepo.List(p)
}

func (s *OrgService) Update(id uuid.UUID, o *models.Org) error {
	o.ID = id
	return s.orgRepo.Update(o)
}

// errDefaultOrgImmutable 拦下默认组织的删除。默认组织由 models.DefaultOrg()
// 定义（slug == "default"），是平台读时自举的锚点：List 在 orgs 表为空时会
// 重新插入它，删掉只会在下次读取时复活，同时清空其服务树，故在 service 层
// 拒绝，绕过 handler 直接调 service 也挡得住。
func errDefaultOrgImmutable() *common.APIError {
	return common.DomainError(common.KindOrg, http.StatusForbidden, 1,
		"the default organization cannot be deleted")
}

func (s *OrgService) Delete(id uuid.UUID) error {
	org, err := s.Get(id)
	if err != nil {
		return err
	}
	if org.Slug == models.DefaultOrg().Slug {
		return errDefaultOrgImmutable()
	}
	if s.groupCounter != nil {
		n, err := s.groupCounter.CountByOrg(id)
		if err != nil {
			return err
		}
		if n > 0 {
			return common.DomainErrorWithReasons(common.KindOrg, http.StatusConflict, 1,
				"org still has service groups",
				fmt.Sprintf("组织下仍有 %d 个服务群；请先删除或迁移到其他组织", n))
		}
	}
	// 平台级管理员权限校验在路由层完成：本方法只经 OrgHandler.RegisterAdminRoutes
	// 挂载于 admin 路由组（与 componentRoleHandler.RegisterAdminRoutes 同手法），
	// 该组挂 RequirePlatformPermission——
	// 与 ACCOUNT-PERMISSION-MODEL §11 步骤 4 的平台守卫收口一致。故此处不重复鉴权。
	//
	// 删除语义（DELETE-CONTRACT §6.4 表格 #1）：
	//   - Org 只做**软删除**（common.Base 含 gorm.DeletedAt，GORM 自动置 deleted_at，
	//     保留恢复窗口），**不**立刻级联物理清除下属资源；
	//   - **不**对 service 做级联（软删或硬删）：物理资源清空走独立运维流程，org
	//     删除保持轻量、可恢复（以 §6.4 更具体的表格为准，详见 internal/cascade 包注释）。
	//   - 若确需清掉某 org 的全部资源，调用方应在 **service 层**走
	//     cascade.Deleter.DeleteServiceSubtree（service→component→artifacts
	//     同事务级联软删 + 制品 GC 标记，并含"无活跃运行"事务内守卫），而非经 org 删除。
	//   - 级联清理 hub RoleBinding（platform/component 两类）+ 活跃 session 见
	//     internal/cascade（坑 2，ACCESS-CONTROL §10）。
	return s.orgRepo.Delete(id)
}
