package service

import (
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// GroupStore is the persistence surface for service groups.
type GroupStore interface {
	Create(*models.ServiceGroup) error
	GetByID(uuid.UUID) (*models.ServiceGroup, error)
	Update(*models.ServiceGroup) error
	UpdateWithCascade(row *models.ServiceGroup, cascade func(tx *gorm.DB, groupID, newOrgID uuid.UUID) error) error
	// DeleteTx removes the group row inside a caller-managed transaction.
	DeleteTx(tx *gorm.DB, id uuid.UUID) error
	// Tx runs fn inside one transaction, for composing DeleteTx with the
	// dependent-row cleanup of other modules.
	Tx(fn func(tx *gorm.DB) error) error
	// ListServiceNames returns up to limit live service names under the group
	// together with the total live count.
	ListServiceNames(groupID uuid.UUID, limit int) (names []string, total int64, err error)
	GetByName(orgID uuid.UUID, name string) (*models.ServiceGroup, error)
	FindByOrg(orgID uuid.UUID) ([]models.ServiceGroup, error)
	ListVisible(orgIDs []uuid.UUID) ([]models.ServiceGroup, error)
	CountVariableGroups(groupID uuid.UUID) (int64, error)
}

// OrgExists reports whether an org row exists (parent liveness for Create and
// for an org change on Update). *orgrepository.OrgRepository satisfies it via
// GetByID; a narrow interface keeps catalog from importing the org model.
type OrgExists interface {
	Exists(uuid.UUID) (bool, error)
}

// GroupService is the application service for service groups — the root of
// the service tree (shared/features/service-group.md §3.1).
type GroupService struct {
	repo           GroupStore
	orgExists      OrgExists
	cascade        OrgCascade
	bindingCleanup BindingCleanup
}

// BindingCleanup removes the service-group admin grants of a deleted group
// inside the caller's transaction. main.go wires it to the permission
// repository's DeleteByResourceTx; the catalog package stays free of
// permission model imports.
type BindingCleanup func(tx *gorm.DB, groupID uuid.UUID) error

// WithBindingCleanup installs the grant cleanup run on group delete.
func (s *GroupService) WithBindingCleanup(c BindingCleanup) *GroupService {
	s.bindingCleanup = c
	return s
}

func NewGroupService(repo GroupStore, orgExists OrgExists) *GroupService {
	return &GroupService{repo: repo, orgExists: orgExists}
}

// CreateInput is the request body of POST /service-groups.
type CreateInput struct {
	Name        string `json:"name"`
	OrgID       string `json:"orgId"`
	Description string `json:"description"`
}

// UpdateInput is the request body of PUT /service-groups/:id. Fields are
// pointers so "absent" and "zero" are distinguishable: an absent orgId keeps
// the current org, an absent description keeps the current description.
// This is the white-list answer to partial PUT vs Save (hub#125): only the
// keys the client sent are overwritten.
type UpdateInput struct {
	Name        *string `json:"name"`
	OrgID       *string `json:"orgId"`
	Description *string `json:"description"`
}

func parseUUID(field, raw string) (uuid.UUID, *common.APIError) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, common.DomainError(common.KindCatalog, http.StatusBadRequest, 1,
			fmt.Sprintf("%s must be a valid uuid", field))
	}
	return id, nil
}

// Create validates the org exists and the name is free in that org.
func (s *GroupService) Create(in *CreateInput) (*models.ServiceGroup, error) {
	if in.Name == "" {
		return nil, common.DomainError(common.KindCatalog, http.StatusBadRequest, 1,
			"name is required")
	}
	orgID, apiErr := parseUUID("orgId", in.OrgID)
	if apiErr != nil {
		return nil, apiErr
	}
	if s.orgExists != nil {
		ok, err := s.orgExists.Exists(orgID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, common.DomainError(common.KindCatalog, http.StatusNotFound, 2,
				"orgId does not exist")
		}
	}
	if _, err := s.repo.GetByName(orgID, in.Name); err == nil {
		return nil, common.DomainErrorWithReasons(common.KindCatalog, http.StatusConflict, 3,
			"service group name already exists in this org",
			fmt.Sprintf("服务群「%s」在所选组织下已存在", in.Name))
	}
	row := &models.ServiceGroup{OrgID: orgID, Name: in.Name, Description: in.Description}
	if err := s.repo.Create(row); err != nil {
		// 并发下两个同名 Create 都过了上面的查重，第二个撞 (org_id, name) 唯一索引；
		// 映射成与查重同款的 409，而不是裸 500。
		if common.IsUniqueViolation(err) {
			return nil, common.DomainErrorWithReasons(common.KindCatalog, http.StatusConflict, 3,
				"service group name already exists in this org",
				fmt.Sprintf("服务群「%s」在所选组织下已存在", in.Name))
		}
		return nil, err
	}
	return s.repo.GetByID(row.ID)
}

// Get returns one group.
func (s *GroupService) Get(id uuid.UUID) (*models.ServiceGroup, error) {
	return s.repo.GetByID(id)
}

// List returns the groups visible to the caller. orgIDs == nil means all
// (platform admin); an empty non-nil slice means nothing. orgFilter narrows
// to one org and is first checked against the caller's scope so a user can
// never probe another org by id. orgName resolves display names.
func (s *GroupService) List(orgIDs []uuid.UUID, orgFilter *uuid.UUID, orgName func(ids []uuid.UUID) (map[uuid.UUID]string, error)) ([]ServiceGroupView, error) {
	if orgFilter != nil && orgIDs != nil {
		allowed := false
		for _, id := range orgIDs {
			if id == *orgFilter {
				allowed = true
				break
			}
		}
		if !allowed {
			return []ServiceGroupView{}, nil
		}
	}
	var rows []models.ServiceGroup
	var err error
	if orgFilter != nil {
		rows, err = s.repo.FindByOrg(*orgFilter)
	} else {
		rows, err = s.repo.ListVisible(orgIDs)
	}
	if err != nil {
		return nil, err
	}
	names := map[uuid.UUID]string{}
	if orgName != nil && len(rows) > 0 {
		seen := map[uuid.UUID]bool{}
		ids := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			if !seen[r.OrgID] {
				seen[r.OrgID] = true
				ids = append(ids, r.OrgID)
			}
		}
		names, err = orgName(ids)
		if err != nil {
			return nil, err
		}
	}
	out := make([]ServiceGroupView, 0, len(rows))
	for _, r := range rows {
		out = append(out, ServiceGroupView{ServiceGroup: r, OrgName: names[r.OrgID]})
	}
	return out, nil
}

// ServiceGroupView is a group plus its org display name.
type ServiceGroupView struct {
	models.ServiceGroup
	OrgName string `json:"orgName"`
}

// Update applies only the submitted keys. A submitted orgId that differs
// from the current one triggers the denormalized-org cascade so historical
// runs / approvals / bindings follow the group into the new org (§3.5).
func (s *GroupService) Update(id uuid.UUID, in *UpdateInput) (*models.ServiceGroup, error) {
	cur, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	orgChanged := false
	if in.OrgID != nil {
		newID, apiErr := parseUUID("orgId", *in.OrgID)
		if apiErr != nil {
			return nil, apiErr
		}
		if newID != cur.OrgID {
			if s.orgExists != nil {
				ok, err := s.orgExists.Exists(newID)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, common.DomainError(common.KindCatalog, http.StatusNotFound, 2,
						"orgId does not exist")
				}
			}
			if in.Name == nil || *in.Name == cur.Name {
				if _, err := s.repo.GetByName(newID, cur.Name); err == nil {
					return nil, common.DomainErrorWithReasons(common.KindCatalog, http.StatusConflict, 3,
						"service group name already exists in this org",
						fmt.Sprintf("服务群「%s」在目标组织下已存在", cur.Name))
				}
			}
			cur.OrgID = newID
			orgChanged = true
		}
	}
	if in.Name != nil {
		if *in.Name != cur.Name {
			if _, err := s.repo.GetByName(cur.OrgID, *in.Name); err == nil {
				return nil, common.DomainErrorWithReasons(common.KindCatalog, http.StatusConflict, 3,
					"service group name already exists in this org",
					fmt.Sprintf("服务群「%s」在该组织下已存在", *in.Name))
			}
		}
		cur.Name = *in.Name
	}
	if in.Description != nil {
		cur.Description = *in.Description
	}
	if orgChanged && s.cascade != nil {
		if err := s.repo.UpdateWithCascade(cur, s.cascade); err != nil {
			return nil, err
		}
	} else if err := s.repo.Update(cur); err != nil {
		return nil, err
	}
	return s.repo.GetByID(id)
}

// OrgCascade receives the open transaction together with the group id and
// its new org, so every denormalized org_id column is rewritten atomically
// with the group row (§3.5). main.go wires the SQL; this package stays free
// of run / permission model imports.
type OrgCascade func(tx *gorm.DB, groupID, newOrgID uuid.UUID) error

// WithOrgCascade installs the §3.5 cascade (main.go wiring).
func (s *GroupService) WithOrgCascade(c OrgCascade) *GroupService {
	s.cascade = c
	return s
}

// Delete refuses while live services or variable groups remain under the
// group (§3.3 seq 4). Variable groups are blocked rather than cascaded: they
// are referenced by component bindings, so a silent drop would leave every
// bound component pointing at a missing group.
func (s *GroupService) Delete(id uuid.UUID) error {
	names, n, err := s.repo.ListServiceNames(id, 5)
	if err != nil {
		return err
	}
	if n > 0 {
		reasons := make([]string, 0, len(names)+1)
		reasons = append(reasons, fmt.Sprintf("服务群下仍有 %d 个服务：%s；请先删除或迁移", n, joinNames(names, int(n))))
		return common.DomainErrorWithReasons(common.KindCatalog, http.StatusConflict, 4,
			"service group still has services", reasons...)
	}
	vg, err := s.repo.CountVariableGroups(id)
	if err != nil {
		return err
	}
	if vg > 0 {
		return common.DomainErrorWithReasons(common.KindCatalog, http.StatusConflict, 5,
			"service group still has variable groups",
			fmt.Sprintf("服务群下仍有 %d 个变量组；请先删除或迁移", vg))
	}
	// 服务群删除与其管理员授权行清理在同一事务：授权行只按 resource_id 匹配，
	// 残留即孤儿授权（资源已不存在却仍可被 ListByResource 查到）。
	return s.repo.Tx(func(tx *gorm.DB) error {
		if err := s.repo.DeleteTx(tx, id); err != nil {
			return err
		}
		if s.bindingCleanup != nil {
			return s.bindingCleanup(tx, id)
		}
		return nil
	})
}

func joinNames(names []string, total int) string {
	out := ""
	for i, n := range names {
		if i > 0 {
			out += "、"
		}
		out += n
	}
	if total > len(names) {
		out += fmt.Sprintf(" 等 %d 个", total)
	}
	return out
}
