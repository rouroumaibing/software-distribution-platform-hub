package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
)

type EnvironmentRepository struct {
	*common.Repository[models.Environment]
}

func NewEnvironmentRepository(db *gorm.DB) *EnvironmentRepository {
	return &EnvironmentRepository{common.NewRepository[models.Environment](db)}
}

func (r *EnvironmentRepository) FindByComponentID(componentID uuid.UUID, p common.Pagination) ([]models.Environment, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB {
		return db.Where("component_id = ?", componentID)
	})
}

// FindAll lists environments platform-wide (paginated); backs the platform
// admin "cluster permissions" page whose environment dropdown spans all
// components.
func (r *EnvironmentRepository) FindAll(p common.Pagination) ([]models.Environment, int64, error) {
	return r.List(p)
}

// ProductionEnvironments returns the subset of environment ids whose row is
// type=production. It backs the 生产强审批 guard (B-11): a trigger against a
// production environment must carry an approval gate.
//
// 一次批量查询而不是逐个环境打一次 —— 触发端点对 fan-out（多环境一次触发）
// 是热路径，N 次查询会把它变成 N+1。
// ProductionEnvironments returns the subset of the given environment ids whose
// row is type=production (hub#117: the environment itself is the unit the
// production-approval guard asks about).
func (r *EnvironmentRepository) ProductionEnvironments(environmentIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(environmentIDs) == 0 {
		return nil, nil
	}
	var out []uuid.UUID
	err := r.DB.Model(&models.Environment{}).
		Where("type = ?", models.TypeProduction).
		Where("id IN ?", environmentIDs).
		Pluck("id", &out).Error
	return out, err
}
