package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
)

// ChartValuesRepository persists the component-scoped chart defaults
// (ComponentChartValues): one row per component, replaced on every
// successful Build.
type ChartValuesRepository struct {
	db *gorm.DB
}

func NewChartValuesRepository(db *gorm.DB) *ChartValuesRepository {
	return &ChartValuesRepository{db: db}
}

// Upsert replaces the component's chart defaults (primary key = component_id).
func (r *ChartValuesRepository) Upsert(row *models.ComponentChartValues) error {
	return r.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "component_id"}},
		UpdateAll: true,
	}).Create(row).Error
}

// Get returns the component's chart defaults, or nil when the component's
// package has never been built.
func (r *ChartValuesRepository) Get(componentID uuid.UUID) (*models.ComponentChartValues, error) {
	var row models.ComponentChartValues
	err := r.db.First(&row, "component_id = ?", componentID).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}
