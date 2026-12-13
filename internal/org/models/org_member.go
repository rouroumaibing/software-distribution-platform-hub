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
type OrgMember struct {
	common.Base
	SubjectType string    `gorm:"size:16;not null;uniqueIndex:idx_org_members_subject_org" json:"subjectType"`
	SubjectID   string    `gorm:"size:256;not null;uniqueIndex:idx_org_members_subject_org" json:"subjectId"`
	OrgID       uuid.UUID `gorm:"type:uuid;not null;index;uniqueIndex:idx_org_members_subject_org" json:"orgId"`
	Role        string    `gorm:"size:16;not null;default:member" json:"role"`
}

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
