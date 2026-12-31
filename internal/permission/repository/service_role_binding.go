package repository

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// ServiceRoleBindingRepository stores service-group / service admin grants.
type ServiceRoleBindingRepository struct {
	DB *gorm.DB
}

func NewServiceRoleBindingRepository(db *gorm.DB) *ServiceRoleBindingRepository {
	return &ServiceRoleBindingRepository{DB: db}
}

func (r *ServiceRoleBindingRepository) Create(b *models.ServiceRoleBinding) error {
	return r.DB.Create(b).Error
}

func (r *ServiceRoleBindingRepository) Get(id uuid.UUID) (*models.ServiceRoleBinding, error) {
	var row models.ServiceRoleBinding
	if err := r.DB.First(&row, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *ServiceRoleBindingRepository) Delete(id uuid.UUID) error {
	return r.DB.Delete(&models.ServiceRoleBinding{}, "id = ?", id).Error
}

// ListByResource returns every live (non-expired) grant on one resource.
func (r *ServiceRoleBindingRepository) ListByResource(resourceType string, resourceID uuid.UUID) ([]models.ServiceRoleBinding, error) {
	var rows []models.ServiceRoleBinding
	err := r.DB.Where("resource_type = ? AND resource_id = ?", resourceType, resourceID).
		Where("expires_at IS NULL OR expires_at > ?", time.Now()).
		Order("granted_at").Find(&rows).Error
	return rows, err
}

// ListMatching returns the live grants on one resource held by the subject:
// user rows match by subject_id, group rows by KC group id only (the groups
// input is the authorization view — ids, not paths). Same shape as
// BindingRepository.ListMatching so the two guards behave identically.
func (r *ServiceRoleBindingRepository) ListMatching(resourceType string, resourceID uuid.UUID, subject string, groups []string) ([]models.ServiceRoleBinding, error) {
	var rows []models.ServiceRoleBinding
	subjectConds := r.DB.Where("subject_type = ? AND subject_id = ?", "user", subject)
	if ids := GroupIDs(groups); len(ids) > 0 {
		subjectConds = subjectConds.Or(r.DB.Where(
			"subject_type = ? AND subject_kc_id IN ?", "group", ids))
	}
	err := r.DB.Where("resource_type = ? AND resource_id = ?", resourceType, resourceID).
		Where(subjectConds).
		Where("expires_at IS NULL OR expires_at > ?", time.Now()).
		Find(&rows).Error
	return rows, err
}

// HasMatching is ListMatching reduced to existence.
func (r *ServiceRoleBindingRepository) HasMatching(resourceType string, resourceID uuid.UUID, subject string, groups []string) (bool, error) {
	rows, err := r.ListMatching(resourceType, resourceID, subject, groups)
	return len(rows) > 0, err
}

// HasAnyOnGroups reports whether the subject holds a group-level grant on
// any of the listed service-group ids (used for parent=service: a service
// group admin may act on every service under the group).
func (r *ServiceRoleBindingRepository) HasAnyOnGroups(groupIDs []uuid.UUID, subject string, groups []string) (bool, error) {
	if len(groupIDs) == 0 {
		return false, nil
	}
	var rows []models.ServiceRoleBinding
	subjectConds := r.DB.Where("subject_type = ? AND subject_id = ?", "user", subject)
	if ids := GroupIDs(groups); len(ids) > 0 {
		subjectConds = subjectConds.Or(r.DB.Where(
			"subject_type = ? AND subject_kc_id IN ?", "group", ids))
	}
	err := r.DB.Where("resource_type = ? AND resource_id IN ?", models.ServiceBindingGroup, groupIDs).
		Where(subjectConds).
		Where("expires_at IS NULL OR expires_at > ?", time.Now()).
		Limit(1).Find(&rows).Error
	return len(rows) > 0, err
}

// DeleteByResource removes every grant on one resource (resource deletion).
func (r *ServiceRoleBindingRepository) DeleteByResource(resourceType string, resourceID uuid.UUID) error {
	return r.DB.Where("resource_type = ? AND resource_id = ?", resourceType, resourceID).
		Delete(&models.ServiceRoleBinding{}).Error
}

// DeleteByResourceTx is DeleteByResource inside a caller-managed tx.
func (r *ServiceRoleBindingRepository) DeleteByResourceTx(tx *gorm.DB, resourceType string, resourceID uuid.UUID) error {
	return tx.Where("resource_type = ? AND resource_id = ?", resourceType, resourceID).
		Delete(&models.ServiceRoleBinding{}).Error
}

// DeleteBySubjectID removes every grant held by a deleted KC user / group.
func (r *ServiceRoleBindingRepository) DeleteBySubjectID(subjectID string) (int64, error) {
	res := r.DB.Where("subject_id = ?", subjectID).Delete(&models.ServiceRoleBinding{})
	return res.RowsAffected, res.Error
}

// RenameOrgTx rewrites the denormalized org_id for every grant under a
// service group (§3.5 cascade, service_role_bindings leg).
func (r *ServiceRoleBindingRepository) RenameOrgTx(tx *gorm.DB, groupID, newOrgID uuid.UUID) error {
	return tx.Exec(`UPDATE service_role_bindings SET org_id = ?
		WHERE (resource_type = 'service_group' AND resource_id = ?)
		   OR (resource_type = 'service' AND resource_id IN (
				SELECT id FROM services WHERE service_group_id = ? AND deleted_at IS NULL))`,
		newOrgID, groupID, groupID).Error
}
