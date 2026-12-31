package service

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// ServiceBindingStore is the persistence surface for service-group / service
// admin grants. Extracted so IsParentAdmin's branches are unit-testable
// without Postgres; *repository.ServiceRoleBindingRepository satisfies it.
type ServiceBindingStore interface {
	Create(b *models.ServiceRoleBinding) error
	Get(id uuid.UUID) (*models.ServiceRoleBinding, error)
	Delete(id uuid.UUID) error
	ListByResource(resourceType string, resourceID uuid.UUID) ([]models.ServiceRoleBinding, error)
	ListMatching(resourceType string, resourceID uuid.UUID, subject string, groups []string) ([]models.ServiceRoleBinding, error)
	HasAnyOnGroups(groupIDs []uuid.UUID, subject string, groups []string) (bool, error)
}

// GroupOrgResolver resolves a service group to its org. A narrow one-method
// interface keeps the permission package from importing catalog models.
type GroupOrgResolver interface {
	OrgOfGroup(groupID uuid.UUID) (uuid.UUID, error)
}

// ServiceParentResolver resolves a service to its group and its org.
type ServiceParentResolver interface {
	GroupOfService(serviceID uuid.UUID) (uuid.UUID, error)
	OrgOfService(serviceID uuid.UUID) (uuid.UUID, error)
}

// ServiceBindingService manages the two-level admin grants and answers the
// parent-admin question the DomainWriteGuard's `parent` rule family asks
// (shared/features/service-group.md §5.3).
type ServiceBindingService struct {
	repo            ServiceBindingStore
	groupOrg        GroupOrgResolver
	svcOrg          ServiceParentResolver
	groupIDResolver GroupIDResolver
}

func NewServiceBindingService(repo ServiceBindingStore, groupOrg GroupOrgResolver, svcOrg ServiceParentResolver) *ServiceBindingService {
	return &ServiceBindingService{repo: repo, groupOrg: groupOrg, svcOrg: svcOrg}
}

// SetGroupIDResolver injects the Keycloak group-path → id resolver (same
// setter pattern as BindingService: the KC client is built after services).
func (s *ServiceBindingService) SetGroupIDResolver(r GroupIDResolver) { s.groupIDResolver = r }

// ServiceBindingCreateInput is the body of POST .../role-bindings.
type ServiceBindingCreateInput struct {
	SubjectType string     `json:"subjectType"`
	SubjectID   string     `json:"subjectId"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
}

// Create validates the subject shape and inserts a grant. Group subjects are
// resolved to their KC id at write time so the row is id-keyed from the start
// (no path-matching window; a recreated same-name group never inherits it).
func (s *ServiceBindingService) Create(ctx context.Context, resourceType string, resourceID uuid.UUID, in *ServiceBindingCreateInput, grantedBy string) (*models.ServiceRoleBinding, error) {
	if resourceType != models.ServiceBindingGroup && resourceType != models.ServiceBindingService {
		return nil, common.DomainError(common.KindPermission, http.StatusBadRequest, 1, "invalid resourceType")
	}
	if in.SubjectType != SubjectTypeUser && in.SubjectType != SubjectTypeGroup {
		return nil, common.DomainError(common.KindPermission, http.StatusBadRequest, 2, "subjectType must be user or group")
	}
	if in.SubjectID == "" {
		return nil, common.DomainError(common.KindPermission, http.StatusBadRequest, 3, "subjectId is required")
	}
	b := &models.ServiceRoleBinding{
		ResourceType: resourceType,
		ResourceID:   resourceID,
		SubjectType:  in.SubjectType,
		SubjectID:    in.SubjectID,
		Role:         models.ServiceBindingRoleAdmin,
		GrantedBy:    &grantedBy,
		ExpiresAt:    in.ExpiresAt,
	}
	if b.SubjectType == SubjectTypeGroup {
		if err := resolveGroupKCID(ctx, s.groupIDResolver, &b.SubjectKCID, b.SubjectID); err != nil {
			return nil, err
		}
	}
	// Denormalize org at write time (§2.3); best-effort — the grant still
	// authorizes through its resource, the column only speeds per-org queries.
	if orgID, err := s.orgOf(resourceType, resourceID); err == nil {
		b.OrgID = &orgID
	}
	if err := s.repo.Create(b); err != nil {
		return nil, err
	}
	return s.repo.Get(b.ID)
}

func (s *ServiceBindingService) orgOf(resourceType string, resourceID uuid.UUID) (uuid.UUID, error) {
	if resourceType == models.ServiceBindingGroup {
		if s.groupOrg != nil {
			return s.groupOrg.OrgOfGroup(resourceID)
		}
		return uuid.Nil, errors.New("group org resolver not configured")
	}
	if s.svcOrg != nil {
		return s.svcOrg.OrgOfService(resourceID)
	}
	return uuid.Nil, errors.New("service org resolver not configured")
}

// List returns the live grants on a resource.
func (s *ServiceBindingService) List(resourceType, resourceIDStr string) ([]models.ServiceRoleBinding, error) {
	if resourceType != models.ServiceBindingGroup && resourceType != models.ServiceBindingService {
		return nil, common.DomainError(common.KindPermission, http.StatusBadRequest, 1, "invalid resourceType")
	}
	resourceID, err := uuid.Parse(resourceIDStr)
	if err != nil {
		return nil, common.DomainError(common.KindPermission, http.StatusBadRequest, 4, "resourceId must be a uuid")
	}
	return s.repo.ListByResource(resourceType, resourceID)
}

func (s *ServiceBindingService) Delete(id uuid.UUID) error {
	return s.repo.Delete(id)
}

// Get returns one grant (the unbind handler reads the row to learn its
// resource before the CanManage check).
func (s *ServiceBindingService) Get(id uuid.UUID) (*models.ServiceRoleBinding, error) {
	return s.repo.Get(id)
}

// ParentKind names what a `parent` rule points at.
type ParentKind string

const (
	ParentOrg     ParentKind = "org"
	ParentGroup   ParentKind = "service_group"
	ParentService ParentKind = "service"
)

// IsParentAdmin reports whether the subject is an admin of the given parent
// resource, short-circuiting in the order the design spells out (§5.3):
//
//	parent = org:            subject admins that org
//	parent = service_group: ① org admin of the group's org ② group grant
//	parent = service:       ① org admin ② group grant ③ service grant
//
// orgAdminIDs is the caller's admin-org id set, resolved once per request by
// the guard from CurrentOrgAdmins (same source as every other org check).
func (s *ServiceBindingService) IsParentAdmin(parent string, id uuid.UUID, subject string, groups []string, orgAdminIDs []uuid.UUID) (bool, error) {
	isOrgAdmin := func(orgID uuid.UUID) bool {
		for _, o := range orgAdminIDs {
			if o == orgID {
				return true
			}
		}
		return false
	}
	switch ParentKind(parent) {
	case ParentOrg:
		return isOrgAdmin(id), nil
	case ParentGroup:
		orgID, err := s.groupOrg.OrgOfGroup(id)
		if err != nil {
			return false, err
		}
		if isOrgAdmin(orgID) {
			return true, nil
		}
		return s.repo.HasAnyOnGroups([]uuid.UUID{id}, subject, groups)
	case ParentService:
		orgID, err := s.svcOrg.OrgOfService(id)
		if err != nil {
			return false, err
		}
		if isOrgAdmin(orgID) {
			return true, nil
		}
		groupID, err := s.svcOrg.GroupOfService(id)
		if err != nil {
			return false, err
		}
		if ok, err := s.repo.HasAnyOnGroups([]uuid.UUID{groupID}, subject, groups); err != nil {
			return false, err
		} else if ok {
			return true, nil
		}
		rows, err := s.repo.ListMatching(models.ServiceBindingService, id, subject, groups)
		if err != nil {
			return false, err
		}
		return len(rows) > 0, nil
	default:
		return false, errors.New("unknown parent kind")
	}
}

// CanManage reports whether the subject may add/remove admins on a resource:
// the resource's own admin, its group admin (for services), or an org admin.
// Same walk as IsParentAdmin — managing admins is an admin privilege.
func (s *ServiceBindingService) CanManage(resourceType string, resourceID uuid.UUID, subject string, groups []string, orgAdminIDs []uuid.UUID) (bool, error) {
	if resourceType == models.ServiceBindingGroup {
		return s.IsParentAdmin(string(ParentGroup), resourceID, subject, groups, orgAdminIDs)
	}
	return s.IsParentAdmin(string(ParentService), resourceID, subject, groups, orgAdminIDs)
}
