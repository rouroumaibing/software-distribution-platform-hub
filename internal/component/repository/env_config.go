package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
)

// EnvConfigRepository is the append-only store for per-environment values
// documents. Versions are monotonic per (component, environment); every
// save appends a new row and never mutates history, so a run can pin the
// exact version it was launched with.
type EnvConfigRepository struct {
	db *gorm.DB
}

func NewEnvConfigRepository(db *gorm.DB) *EnvConfigRepository {
	return &EnvConfigRepository{db: db}
}

// Latest returns the newest version for the scope, or nil when the scope
// has no document yet (a fresh environment).
func (r *EnvConfigRepository) Latest(componentID, environmentID uuid.UUID) (*models.ComponentEnvConfig, error) {
	var row models.ComponentEnvConfig
	err := r.db.Where("component_id = ? AND environment_id = ?", componentID, environmentID).
		Order("version DESC").First(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// GetByID resolves one row by primary key (the reference a run pins).
func (r *EnvConfigRepository) GetByID(id uuid.UUID) (*models.ComponentEnvConfig, error) {
	var row models.ComponentEnvConfig
	if err := r.db.First(&row, "id = ?", id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// GetVersion resolves one version of the scope. Pass the transaction handle
// when the caller holds one (Save reads the previous row for dedup while
// holding the scope's row lock); r.db otherwise.
func (r *EnvConfigRepository) GetVersion(tx *gorm.DB, componentID, environmentID uuid.UUID, version int) (*models.ComponentEnvConfig, error) {
	var row models.ComponentEnvConfig
	err := tx.Where("component_id = ? AND environment_id = ? AND version = ?", componentID, environmentID, version).
		First(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// ListVersions returns the scope's versions newest-first (meta rows for the
// history drawer; bodies are small so no deferred loading is wired).
func (r *EnvConfigRepository) ListVersions(componentID, environmentID uuid.UUID, limit int) ([]models.ComponentEnvConfig, error) {
	var rows []models.ComponentEnvConfig
	q := r.db.Where("component_id = ? AND environment_id = ?", componentID, environmentID).
		Order("version DESC")
	if limit > 0 {
		q = q.Limit(limit)
	}
	err := q.Find(&rows).Error
	return rows, err
}

// Append adds one version inside the caller's transaction, allocating
// version = latest + 1 under a row lock so concurrent saves across hub
// replicas serialize. The unique index is the last line of defense on an
// empty scope (one concurrent first-append wins, the other fails).
func (r *EnvConfigRepository) Append(tx *gorm.DB, row *models.ComponentEnvConfig) error {
	latest, err := r.LockLatest(tx, row.ComponentID, row.EnvironmentID)
	if err != nil {
		return err
	}
	row.Version = latest + 1
	return tx.Create(row).Error
}

// LockLatest selects the newest row of the scope FOR UPDATE and returns its
// version (0 when the scope is empty).
func (r *EnvConfigRepository) LockLatest(tx *gorm.DB, componentID, environmentID uuid.UUID) (int, error) {
	var rows []models.ComponentEnvConfig
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("component_id = ? AND environment_id = ?", componentID, environmentID).
		Order("version DESC").Limit(1).Find(&rows).Error
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rows[0].Version, nil
}

// Tx exposes the raw handle so a save can allocate + insert atomically.
func (r *EnvConfigRepository) Tx() *gorm.DB { return r.db }

// CountByEnvironment reports how many components carry a values document
// for the environment — the "you are about to delete N configs" audit
// figure EnvironmentService.Delete logs before a delete (DELETE-CONTRACT
// §6.4 #8). Counts distinct components, not versions.
func (r *EnvConfigRepository) CountByEnvironment(envID uuid.UUID) (int64, error) {
	var n int64
	err := r.db.Model(&models.ComponentEnvConfig{}).
		Where("environment_id = ?", envID).
		Distinct("component_id").Count(&n).Error
	return n, err
}
