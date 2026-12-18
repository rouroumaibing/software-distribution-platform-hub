package repository

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

type TargetRepository struct {
	*common.Repository[models.Target]
}

func NewTargetRepository(db *gorm.DB) *TargetRepository {
	return &TargetRepository{common.NewRepository[models.Target](db)}
}

// GetByName resolves a target by its unique Name (the identifier a Runner
// presents as X-Target-Name when it dials the gateway).
func (r *TargetRepository) GetByName(name string) (*models.Target, error) {
	var tg models.Target
	if err := r.DB.First(&tg, "name = ?", name).Error; err != nil {
		return nil, err
	}
	return &tg, nil
}

// RecordExecVersion persists the executor build a target last ran, as
// self-reported on an exec status frame. It is a two-column UPDATE rather
// than a whole-row save: the version arrives on the callback path, which
// must never race the console's PUT (whole-row save would carry a stale
// Status / credential set and write it back). A new version always stamps
// LastHeartbeatAt so "executor reachable" is observable again.
func (r *TargetRepository) RecordExecVersion(id uuid.UUID, version string, at time.Time) error {
	updates := map[string]any{"last_heartbeat_at": at}
	if version != "" {
		updates["agent_version"] = version
	}
	return r.DB.Model(&models.Target{}).Where("id = ?", id).Updates(updates).Error
}

// Legacy agent-era columns (group-level enroll token) remain on the row for
// schema stability (AutoMigrate is add-only); no writer remains since the
// enroll flow retired with the outbound-reflux channel (issue #38).
