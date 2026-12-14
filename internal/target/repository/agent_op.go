package repository

import (
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// AgentOpRepository persists hub-issued agent operations (§9.9 / §9.5).
type AgentOpRepository struct{ db *gorm.DB }

func NewAgentOpRepository(db *gorm.DB) *AgentOpRepository { return &AgentOpRepository{db: db} }

func (r *AgentOpRepository) Create(op *models.AgentOp) error {
	return r.db.Create(op).Error
}

func (r *AgentOpRepository) GetByID(id uuid.UUID) (*models.AgentOp, error) {
	var op models.AgentOp
	if err := r.db.First(&op, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &op, nil
}

func (r *AgentOpRepository) ListByTarget(targetID uuid.UUID, p common.Pagination) ([]models.AgentOp, int64, error) {
	var (
		items []models.AgentOp
		total int64
	)
	if err := r.db.Model(&models.AgentOp{}).Where("target_id = ?", targetID).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if err := r.db.Where("target_id = ?", targetID).
		Order("created_at DESC").
		Limit(p.PageSize).Offset((p.Page - 1) * p.PageSize).
		Find(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// UpdateStatus persists a lifecycle transition reported by the Runner. The
// current status is compared in the WHERE clause so a late report for an op
// that already moved on (or was drained by another hub instance) is a no-op
// rather than a rewind; the caller validates transition legality first.
func (r *AgentOpRepository) UpdateStatus(id uuid.UUID, from, to, message string) error {
	q := r.db.Model(&models.AgentOp{}).
		Where("id = ? AND status = ?", id, from).
		Updates(map[string]any{"status": to, "message": message})
	return q.Error
}

// MarkDispatched claims a queued op for the HTTP pull delivery (claim 占坑):
// only a still-queued row flips, so concurrent claim callers collapse to a
// single delivery and a late WS-era push can never double-hand the op.
// Returns the number of rows actually updated (0 == another caller won).
func (r *AgentOpRepository) MarkDispatched(id uuid.UUID) (int64, error) {
	res := r.db.Model(&models.AgentOp{}).
		Where("id = ? AND status = ?", id, models.AgentOpQueued).
		Updates(map[string]any{"status": models.AgentOpDispatched, "message": "claimed via pull"})
	return res.RowsAffected, res.Error
}

// AppendLog persists one streamed output chunk. Seq is assigned by scanning
// the op's current max — ops are low-volume (one exec at a time per target),
// a COUNT-based max is proportionate; a sequence table would be over-engineering.
// The op row lock serializes concurrent chunk frames for the same op, so two
// simultaneous appends cannot read the same max and land as duplicate seqs.
func (r *AgentOpRepository) AppendLog(opID uuid.UUID, stream, chunk string) (*models.AgentOpLog, error) {
	var row *models.AgentOpLog
	err := r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT id FROM agent_ops WHERE id = ? FOR UPDATE", opID).Error; err != nil {
			return err
		}
		var maxSeq int
		if err := tx.Model(&models.AgentOpLog{}).Where("op_id = ?", opID).
			Select("COALESCE(MAX(seq), 0)").Scan(&maxSeq).Error; err != nil {
			return err
		}
		row = &models.AgentOpLog{OpID: opID, Seq: maxSeq + 1, Stream: stream, Chunk: chunk}
		return tx.Create(row).Error
	})
	if err != nil {
		return nil, err
	}
	return row, nil
}

// ListLogs returns an op's chunks in arrival order — the SSE replay source.
func (r *AgentOpRepository) ListLogs(opID uuid.UUID) ([]models.AgentOpLog, error) {
	var items []models.AgentOpLog
	if err := r.db.Where("op_id = ?", opID).Order("seq ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}

// ListQueuedByTarget returns the dispatchable ops (exec / upgrade) a target's
// Runner can claim — the pull-claim candidate list (coordination-design §2.6).
// install stays queued by design: it completes by enroll 对账, not delivery
// (§9.9), so it is excluded here.
func (r *AgentOpRepository) ListQueuedByTarget(targetID uuid.UUID) ([]models.AgentOp, error) {
	var items []models.AgentOp
	if err := r.db.Where("target_id = ? AND status = ? AND op_type IN ?",
		targetID, models.AgentOpQueued, []string{models.AgentOpExec, models.AgentOpUpgrade}).
		Order("created_at ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}

// ListByTargetStatusType returns ops of one target filtered by lifecycle
// status and op type — the upgrade-reconciliation lookup
// (INSTALL-UPGRADE-EXECUTOR-DESIGN §4.2: on agent_info, find running upgrade
// ops whose Detail matches the reported version).
func (r *AgentOpRepository) ListByTargetStatusType(targetID uuid.UUID, status, opType string) ([]models.AgentOp, error) {
	var items []models.AgentOp
	if err := r.db.Where("target_id = ? AND status = ? AND op_type = ?",
		targetID, status, opType).
		Order("created_at ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}

// ListTargetsWithRunningUpgrades returns the distinct target IDs that have a
// running upgrade op — the sweep input for the upgrade timeout reconciler.
func (r *AgentOpRepository) ListTargetsWithRunningUpgrades() ([]uuid.UUID, error) {
	var ids []uuid.UUID
	if err := r.db.Model(&models.AgentOp{}).
		Where("status = ? AND op_type = ?", models.AgentOpRunning, models.AgentOpUpgrade).
		Distinct().Pluck("target_id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// ListByStatus returns every op (any target) in one lifecycle status — the
// approval-center listing (pending_approval) and the approval-timeout sweep
// both read the full table by status, not scoped to a single target.
func (r *AgentOpRepository) ListByStatus(status string) ([]models.AgentOp, error) {
	var items []models.AgentOp
	if err := r.db.Where("status = ?", status).
		Order("created_at ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}
