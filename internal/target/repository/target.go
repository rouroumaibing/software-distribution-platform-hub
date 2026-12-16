package repository

import (
	"errors"

	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// ErrEnrollTokenInvalid reports an enroll token that cannot be consumed:
// unknown, expired, or (when a name assertion was supplied) bound to a
// differently named target. The gateway maps all of these to one 401 — no
// oracle about which check failed.
var ErrEnrollTokenInvalid = errors.New("enroll token invalid or already used")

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

// Per-target runner credentials moved to runner_instances (RUNNER-IDENTITY-1N-
// 2026-12-16 §2): enroll consumption, credential lookup and rotation live in
// RunnerInstanceRepository. The target row keeps only the group-level enroll
// token columns.
