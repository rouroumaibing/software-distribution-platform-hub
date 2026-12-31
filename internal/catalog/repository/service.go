package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

type ServiceRepository struct {
	*common.Repository[models.Service]
}

func NewServiceRepository(db *gorm.DB) *ServiceRepository {
	return &ServiceRepository{common.NewRepository[models.Service](db)}
}

func (r *ServiceRepository) FindByServiceGroupID(groupID uuid.UUID, p common.Pagination) ([]models.Service, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB {
		return db.Where("service_group_id = ?", groupID)
	})
}

// FindByOrg lists services across every group the org owns.
func (r *ServiceRepository) FindByOrg(orgID uuid.UUID, p common.Pagination) ([]models.Service, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB {
		return db.Joins("JOIN service_groups sg ON sg.id = services.service_group_id").
			Where("sg.org_id = ?", orgID)
	})
}

// ListVisible lists services restricted to the given orgs (nil = all).
func (r *ServiceRepository) ListVisible(orgIDs []uuid.UUID, p common.Pagination) ([]models.Service, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB {
		if orgIDs == nil {
			return db
		}
		if len(orgIDs) == 0 {
			return db.Where("1 = 0")
		}
		return db.Joins("JOIN service_groups sg ON sg.id = services.service_group_id").
			Where("sg.org_id IN ?", orgIDs)
	})
}

// OrgID resolves the org a service belongs to (service → group → org).
func (r *ServiceRepository) OrgID(serviceID uuid.UUID) (uuid.UUID, error) {
	var orgID uuid.UUID
	row := r.DB.Raw(`SELECT sg.org_id FROM services s
		JOIN service_groups sg ON sg.id = s.service_group_id
		WHERE s.id = ? AND s.deleted_at IS NULL`, serviceID).Row()
	if err := row.Scan(&orgID); err != nil {
		return uuid.Nil, err
	}
	return orgID, nil
}

// GroupID resolves the service group a service belongs to.
func (r *ServiceRepository) GroupID(serviceID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	row := r.DB.Raw(`SELECT service_group_id FROM services
		WHERE id = ? AND deleted_at IS NULL`, serviceID).Row()
	if err := row.Scan(&id); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}
