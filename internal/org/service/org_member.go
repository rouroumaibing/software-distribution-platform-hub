package service

import (
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/repository"
)

// MemberStore is the narrow persistence surface for the relation rows;
// *repository.OrgMemberRepository satisfies it unchanged. OrgLookup is the
// read side of the org itself (the relation must point at an existing org);
// *repository.OrgRepository satisfies it unchanged.
type MemberStore interface {
	Upsert(m *models.OrgMember) error
	GetByID(id uuid.UUID) (*repository.OrgMembershipRow, error)
	ListByOrg(orgID uuid.UUID) ([]repository.OrgMembershipRow, error)
	ListBySubject(subjectType, subjectID string) ([]repository.OrgMembershipRow, error)
	ListAll() ([]repository.OrgMembershipRow, error)
	Delete(id uuid.UUID) error
}

type OrgLookup interface {
	GetByID(id uuid.UUID) (*models.Org, error)
}

// OrgMemberService validates and persists the org membership relations. The
// org CRUD (OrgService) owns the organization itself; this service only owns
// the "subject ↔ org" relation rows — resource creation flows never carry an
// org, the relation is written explicitly (frontend picks the org, the id is
// persisted).
type OrgMemberService struct {
	store MemberStore
	orgs  OrgLookup
}

func NewOrgMemberService(store MemberStore, orgs OrgLookup) *OrgMemberService {
	return &OrgMemberService{store: store, orgs: orgs}
}

// BindParams is the bind request body: which principal joins which org, with
// which role. subjectId is the Keycloak `sub` (user) or the group path with
// the leading slash (group) — the same ids RBAC bindings key on.
type BindParams struct {
	OrgID       uuid.UUID `json:"orgId"`
	SubjectType string    `json:"subjectType"`
	SubjectID   string    `json:"subjectId"`
	Role        string    `json:"role"`
}

func errInvalidMemberField(field, detail string) *common.APIError {
	return common.DomainError(common.KindOrg, http.StatusBadRequest, 2,
		fmt.Sprintf("invalid org membership %s: %s", field, detail))
}

// Bind validates and upserts one membership. Role defaults to member; the
// org must exist; subject ids must be non-empty.
func (s *OrgMemberService) Bind(in *BindParams) (*models.OrgMember, error) {
	switch in.SubjectType {
	case models.OrgSubjectUser, models.OrgSubjectGroup:
	default:
		return nil, errInvalidMemberField("subjectType", "must be user or group")
	}
	if in.SubjectID == "" {
		return nil, errInvalidMemberField("subjectId", "must not be empty")
	}
	if in.OrgID == uuid.Nil {
		return nil, errInvalidMemberField("orgId", "must not be empty")
	}
	if _, err := s.orgs.GetByID(in.OrgID); err != nil {
		return nil, err
	}
	role := in.Role
	if role == "" {
		role = models.OrgMemberRoleMember
	}
	if !models.IsValidOrgMemberRole(role) {
		return nil, errInvalidMemberField("role", "must be member or admin")
	}
	m := &models.OrgMember{
		SubjectType: in.SubjectType,
		SubjectID:   in.SubjectID,
		OrgID:       &in.OrgID,
		Role:        role,
	}
	if err := s.store.Upsert(m); err != nil {
		return nil, err
	}
	return m, nil
}

func (s *OrgMemberService) ListByOrg(orgID uuid.UUID) ([]repository.OrgMembershipRow, error) {
	return s.store.ListByOrg(orgID)
}

func (s *OrgMemberService) ListBySubject(subjectType, subjectID string) ([]repository.OrgMembershipRow, error) {
	switch subjectType {
	case models.OrgSubjectUser, models.OrgSubjectGroup:
	default:
		return nil, errInvalidMemberField("subjectType", "must be user or group")
	}
	if subjectID == "" {
		return nil, errInvalidMemberField("subjectId", "must not be empty")
	}
	return s.store.ListBySubject(subjectType, subjectID)
}

// ListAll returns every membership (org join included). Used by the console
// directory page to render per-subject org columns without N queries.
func (s *OrgMemberService) ListAll() ([]repository.OrgMembershipRow, error) {
	return s.store.ListAll()
}

// errDefaultAdminMembershipImmutable 拦下 bootstrap 组织归属的解绑。该归属
// （group /admin → default org 或 all-org 作用域，role admin）是 admin 的组织
// 管理员身份锚点：解绑会让 admin 失去对应范围的组织管理员身份，与默认组织/
// 组/平台绑定同一公理。
func errDefaultAdminMembershipImmutable() *common.APIError {
	return common.DomainError(common.KindOrg, http.StatusForbidden, 3,
		"the default admin organization membership cannot be removed")
}

// isDefaultAdminMembership 判定一条归属是否为 bootstrap 组织管理员锚点，
// 两种形态都算：default 组织行（org_id 指向 default）与 all-org 作用域行
// （org_id NULL）。group 主体 /admin + admin 角色 + 二者之一的范围，缺一即
// 非锚点，放行解绑。
func isDefaultAdminMembership(row *repository.OrgMembershipRow) bool {
	return row != nil &&
		row.SubjectType == models.OrgSubjectGroup &&
		row.SubjectID == builtinAdminGroup &&
		row.Role == models.OrgMemberRoleAdmin &&
		(row.OrgID == nil || row.OrgSlug == models.DefaultOrg().Slug)
}

func (s *OrgMemberService) Unbind(id uuid.UUID) error {
	row, err := s.store.GetByID(id)
	if err != nil {
		return err
	}
	if isDefaultAdminMembership(row) {
		return errDefaultAdminMembershipImmutable()
	}
	return s.store.Delete(id)
}
