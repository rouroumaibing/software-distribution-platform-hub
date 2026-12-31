package repository

import (
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// ServiceGroupRepository stores service groups (service tree roots).
type ServiceGroupRepository struct {
	*common.Repository[models.ServiceGroup]
}

func NewServiceGroupRepository(db *gorm.DB) *ServiceGroupRepository {
	return &ServiceGroupRepository{common.NewRepository[models.ServiceGroup](db)}
}

// FindByOrg lists the groups owned by one org, ordered by name.
func (r *ServiceGroupRepository) FindByOrg(orgID uuid.UUID) ([]models.ServiceGroup, error) {
	var rows []models.ServiceGroup
	err := r.DB.Where("org_id = ?", orgID).Order("name").Find(&rows).Error
	return rows, err
}

// ListVisible lists groups restricted to the given org ids.
// orgIDs == nil → unfiltered (platform admin view); len == 0 → empty set
// (subject has no org membership). Never treat "no scope" as "all".
func (r *ServiceGroupRepository) ListVisible(orgIDs []uuid.UUID) ([]models.ServiceGroup, error) {
	var rows []models.ServiceGroup
	if orgIDs != nil && len(orgIDs) == 0 {
		return rows, nil
	}
	q := r.DB.Order("name")
	if orgIDs != nil {
		q = q.Where("org_id IN ?", orgIDs)
	}
	err := q.Find(&rows).Error
	return rows, err
}

// Exists reports whether a group row exists for the given id.
func (r *ServiceGroupRepository) Exists(id uuid.UUID) (bool, error) {
	var n int64
	err := r.DB.Model(&models.ServiceGroup{}).Where("id = ?", id).Count(&n).Error
	return n > 0, err
}

// ErrNameTaken reports a (org_id, name) conflict.
var ErrNameTaken = errors.New("service group name already taken in org")

// GetByName finds a group by its (org, name) pair.
func (r *ServiceGroupRepository) GetByName(orgID uuid.UUID, name string) (*models.ServiceGroup, error) {
	var row models.ServiceGroup
	if err := r.DB.First(&row, "org_id = ? AND name = ?", orgID, name).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// ListServiceNames returns up to limit live service names under the group
// together with the total live count, in one query so the refusal message
// (names + count) can never disagree with itself.
func (r *ServiceGroupRepository) ListServiceNames(groupID uuid.UUID, limit int) ([]string, int64, error) {
	var rows []struct {
		Name  string
		Total int64
	}
	err := r.DB.Model(&models.Service{}).
		Select("name, COUNT(*) OVER() AS total").
		Where("service_group_id = ? AND deleted_at IS NULL", groupID).
		Order("name").Limit(limit).
		Scan(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	names := make([]string, 0, len(rows))
	var total int64
	for _, row := range rows {
		names = append(names, row.Name)
		total = row.Total
	}
	return names, total, nil
}

// GroupExists reports whether a group row exists (parent-liveness guard for
// service Create).
func (r *ServiceGroupRepository) GroupExists(id uuid.UUID) (bool, error) {
	return r.Exists(id)
}

// UpdateWithCascade persists the group row and runs the denormalized-org
// cascade in one transaction.
func (r *ServiceGroupRepository) UpdateWithCascade(row *models.ServiceGroup, cascade func(tx *gorm.DB, groupID, newOrgID uuid.UUID) error) error {
	return r.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(row).Error; err != nil {
			return err
		}
		if cascade != nil {
			return cascade(tx, row.ID, row.OrgID)
		}
		return nil
	})
}

// Delete removes the group row. Callers that own dependent rows (the
// permission module's service_role_bindings) run their own cleanup in the
// same transaction via DeleteTx.
func (r *ServiceGroupRepository) Delete(id uuid.UUID) error {
	return r.DB.Delete(&models.ServiceGroup{}, "id = ?", id).Error
}

// DeleteTx removes the group row inside a caller-managed transaction so
// dependent-row cleanup in other modules can join it atomically.
func (r *ServiceGroupRepository) DeleteTx(tx *gorm.DB, id uuid.UUID) error {
	return tx.Delete(&models.ServiceGroup{}, "id = ?", id).Error
}

// OrgID resolves the org a group belongs to (parent-admin lookup).
func (r *ServiceGroupRepository) OrgID(groupID uuid.UUID) (uuid.UUID, error) {
	var orgID uuid.UUID
	row := r.DB.Raw(`SELECT org_id FROM service_groups WHERE id = ?`, groupID).Row()
	if err := row.Scan(&orgID); err != nil {
		return uuid.Nil, err
	}
	return orgID, nil
}

// DB exposes the underlying handle for cross-module transaction composition.
func (r *ServiceGroupRepository) Tx(fn func(tx *gorm.DB) error) error {
	return r.DB.Transaction(fn)
}

// CountVariableGroups reports how many variable groups hang off the group.
// Raw table name: the variable_groups model lives in the component package,
// which catalog must not import.
func (r *ServiceGroupRepository) CountVariableGroups(groupID uuid.UUID) (int64, error) {
	var n int64
	err := r.DB.Table("variable_groups").Where("service_group_id = ?", groupID).Count(&n).Error
	return n, err
}

// CountByOrg reports how many service groups an org owns (org delete guard).
func (r *ServiceGroupRepository) CountByOrg(orgID uuid.UUID) (int64, error) {
	var n int64
	err := r.DB.Model(&models.ServiceGroup{}).Where("org_id = ?", orgID).Count(&n).Error
	return n, err
}
