package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

type RoleAPIMappingRepository struct {
	*common.Repository[models.RoleAPIMapping]
}

func NewRoleAPIMappingRepository(db *gorm.DB) *RoleAPIMappingRepository {
	return &RoleAPIMappingRepository{common.NewRepository[models.RoleAPIMapping](db)}
}

// ListByRole returns every API action mapped to a role (platform | component).
func (r *RoleAPIMappingRepository) ListByRole(kind string, roleID uuid.UUID) ([]models.RoleAPIMapping, error) {
	var rows []models.RoleAPIMapping
	if err := r.DB.Where("role_kind = ? AND role_id = ?", kind, roleID).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListByRoles is the batch form of ListByRole: every mapping row for the
// given kind whose role_id is in ids, returned grouped by role. One query
// regardless of how many roles the caller is resolving.
func (r *RoleAPIMappingRepository) ListByRoles(kind string, ids []uuid.UUID) (map[uuid.UUID][]models.RoleAPIMapping, error) {
	out := make(map[uuid.UUID][]models.RoleAPIMapping, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []models.RoleAPIMapping
	if err := r.DB.Where("role_kind = ? AND role_id IN ?", kind, ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.RoleID] = append(out[row.RoleID], row)
	}
	return out, nil
}

// DeleteByRole removes every mapping for a role, used by the idempotent
// SyncFromRoles reconcile so the table never accumulates stale actions.
func (r *RoleAPIMappingRepository) DeleteByRole(kind string, roleID uuid.UUID) error {
	return r.DB.Where("role_kind = ? AND role_id = ?", kind, roleID).Delete(&models.RoleAPIMapping{}).Error
}
