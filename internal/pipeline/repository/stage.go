package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
)

type StageRepository struct {
	*common.Repository[models.PipelineStage]
}

func NewStageRepository(db *gorm.DB) *StageRepository {
	return &StageRepository{common.NewRepository[models.PipelineStage](db)}
}

func (r *StageRepository) ListByPipelineID(pipelineID uuid.UUID) ([]models.PipelineStage, error) {
	var stages []models.PipelineStage
	err := r.DB.Where("pipeline_id = ?", pipelineID).Order("sequence asc").Find(&stages).Error
	return stages, err
}

// Reorder 在单事务内完成两阶段写入（负数区 → 目标值），见 service.StageStore 的注释。
// 两阶段必须同事务：分两个事务写，第一个事务提交后活跃行是负数序号，任何读路径
// （ListByPipelineID 的 order by sequence）都会给出错误顺序。
func (r *StageRepository) Reorder(moves []models.StageMove) error {
	if len(moves) == 0 {
		return nil
	}
	return r.DB.Transaction(func(tx *gorm.DB) error {
		for _, m := range moves {
			res := tx.Model(&models.PipelineStage{}).
				Where("id = ?", m.ID).
				Updates(map[string]any{"sequence": -m.Sequence})
			if res.Error != nil {
				return res.Error
			}
		}
		for _, m := range moves {
			patch := map[string]any{"sequence": m.Sequence}
			if m.ExecutionMode != "" {
				patch["execution_mode"] = m.ExecutionMode
			}
			res := tx.Model(&models.PipelineStage{}).
				Where("id = ?", m.ID).
				Updates(patch)
			if res.Error != nil {
				return res.Error
			}
		}
		return nil
	})
}
