package models

import (
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// OrgMemberRole is the role a subject holds within an organization.
const (
	OrgMemberRoleMember = "member"
	OrgMemberRoleAdmin  = "admin"
)

// OrgSubjectType is the principal kind an org membership refers to. Group
// subjects keep the Keycloak group path as their id (the same id RBAC bindings
// use); user subjects use the Keycloak `sub` claim.
const (
	OrgSubjectUser  = "user"
	OrgSubjectGroup = "group"
)

// OrgMember is the hub-side source of truth for "which organization does this
// principal belong to, and is it an org admin". Identity itself stays in
// Keycloak; the org dimension is a hub resource and never inferred from a
// token group claim (ACCESS-CONTROL §3).
//
// OrgID == nil marks the all-org scope (the "All" level): the subject holds
// the row's role in *every* organization, including ones created later. The
// scope is resolved at authorization time (repository.ResolveForSubjects
// expands it), never materialized per org — the same stance as a
// ClusterRoleBinding or a `GRANT … ON *.*` (ORG-ALL-SCOPE §2).
type OrgMember struct {
	common.Base
	SubjectType string     `gorm:"size:16;not null;uniqueIndex:idx_org_members_subject_org" json:"subjectType"`
	SubjectID   string     `gorm:"size:256;not null;uniqueIndex:idx_org_members_subject_org" json:"subjectId"`
	OrgID       *uuid.UUID `gorm:"type:uuid;index;uniqueIndex:idx_org_members_subject_org" json:"orgId,omitempty"`
	Role        string     `gorm:"size:16;not null;default:member" json:"role"`
}

// IsAllOrg reports whether the row carries the all-org scope (org_id NULL).
func (m *OrgMember) IsAllOrg() bool { return m.OrgID == nil }

func (OrgMember) TableName() string { return "org_members" }

// BeforeCreate normalizes the role so a blank input cannot bypass the member
// default through a direct repository create.
func (m *OrgMember) BeforeCreate(*gorm.DB) error {
	if m.Role != OrgMemberRoleAdmin {
		m.Role = OrgMemberRoleMember
	}
	return nil
}

// IsValidRole reports whether r is one of the two supported org roles.
func IsValidOrgMemberRole(r string) bool {
	return r == OrgMemberRoleMember || r == OrgMemberRoleAdmin
}
