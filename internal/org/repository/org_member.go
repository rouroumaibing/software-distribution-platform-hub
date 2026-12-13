package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
)

// OrgMembershipRow is the flat projection the runtime resolver and the
// membership list endpoint need: the binding row plus the org's slug/name so
// callers never need a second query to present or consume the org dimension.
type OrgMembershipRow struct {
	models.OrgMember
	OrgSlug string `json:"orgSlug"`
	OrgName string `json:"orgName"`
}

// OrgMemberRepository persists the hub-side org membership relations
// (org_members). Identity stays in Keycloak; this table is the single source
// of truth for "which org does this subject belong to" (ACCESS-CONTROL §3).
type OrgMemberRepository struct{ db *gorm.DB }

func NewOrgMemberRepository(db *gorm.DB) *OrgMemberRepository {
	return &OrgMemberRepository{db: db}
}

// Upsert writes one membership row, reconciling the role when the relation
// already exists (the (subject_type, subject_id, org_id) unique key is the
// idempotency anchor — re-adding a member just updates the role).
func (r *OrgMemberRepository) Upsert(m *models.OrgMember) error {
	var existing models.OrgMember
	err := r.db.Where("subject_type = ? AND subject_id = ? AND org_id = ?",
		m.SubjectType, m.SubjectID, m.OrgID).First(&existing).Error
	if err == nil {
		existing.Role = m.Role
		return r.db.Save(&existing).Error
	}
	if err != gorm.ErrRecordNotFound {
		return err
	}
	return r.db.Create(m).Error
}

// ListByOrg returns the membership rows of one organization (with org
// slug/name joined for display).
func (r *OrgMemberRepository) ListByOrg(orgID uuid.UUID) ([]OrgMembershipRow, error) {
	return r.list(r.db.Where("org_members.org_id = ?", orgID))
}

// ListBySubject returns the membership rows of one principal (user `sub` or
// group path) across every org.
func (r *OrgMemberRepository) ListBySubject(subjectType, subjectID string) ([]OrgMembershipRow, error) {
	return r.list(r.db.Where("org_members.subject_type = ? AND org_members.subject_id = ?", subjectType, subjectID))
}

func (r *OrgMemberRepository) list(q *gorm.DB) ([]OrgMembershipRow, error) {
	var rows []OrgMembershipRow
	err := q.
		Select("org_members.*, orgs.slug AS org_slug, orgs.name AS org_name").
		Joins("JOIN orgs ON orgs.id = org_members.org_id AND orgs.deleted_at IS NULL").
		Order("org_members.created_at").
		Find(&rows).Error
	return rows, err
}

// ListAll returns every membership row with the org join. The relation table
// is small (orgs × principals), so the console directory page fetches it in
// one call and groups by subject client-side.
func (r *OrgMemberRepository) ListAll() ([]OrgMembershipRow, error) {
	return r.list(r.db)
}

// GetByID returns one membership row with the org slug/name joined, or nil
// when the row no longer exists. The service guard needs the org slug to
// recognize the bootstrap default-org admin membership before unbind.
func (r *OrgMemberRepository) GetByID(id uuid.UUID) (*OrgMembershipRow, error) {
	var row OrgMembershipRow
	err := r.db.
		Select("org_members.*, orgs.slug AS org_slug, orgs.name AS org_name").
		Joins("JOIN orgs ON orgs.id = org_members.org_id AND orgs.deleted_at IS NULL").
		Where("org_members.id = ?", id).
		First(&row).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// Delete removes one membership row by its primary key.
func (r *OrgMemberRepository) Delete(id uuid.UUID) error {
	return r.db.Delete(&models.OrgMember{}, "id = ?", id).Error
}

// DeleteBySubjectID clears every membership of a principal regardless of type
// — the delete-cascade path (deleting a KC user or group must not leave the
// org relation orphaned, same stance as the RoleBinding cascade, 坑2).
func (r *OrgMemberRepository) DeleteBySubjectID(subjectID string) (int64, error) {
	res := r.db.Where("subject_id = ?", subjectID).Delete(&models.OrgMember{})
	return res.RowsAffected, res.Error
}

// ResolveForSubjects resolves the org memberships for a request's principals
// (the token `sub` plus its group paths) in one query. It returns slug+role
// rows — everything the orgs / orgAdmins context dimensions need. Empty input
// returns nil without touching the DB.
func (r *OrgMemberRepository) ResolveForSubjects(subjectIDs []string) ([]OrgMembershipRow, error) {
	if len(subjectIDs) == 0 {
		return nil, nil
	}
	var rows []OrgMembershipRow
	err := r.db.
		Select("org_members.role, orgs.slug").
		Joins("JOIN orgs ON orgs.id = org_members.org_id AND orgs.deleted_at IS NULL").
		Where("org_members.subject_id IN ?", subjectIDs).
		Find(&rows).Error
	return rows, err
}
