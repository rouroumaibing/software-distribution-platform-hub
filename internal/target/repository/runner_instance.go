package repository

import (
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// RunnerInstanceRepository owns the runner_instances table — the 1:N runner
// identity store (RUNNER-IDENTITY-1N-2026-12-16 §2): one row per enrolled
// runner replica, each with its own credential + rotation grace column.
type RunnerInstanceRepository struct {
	db *gorm.DB
}

func NewRunnerInstanceRepository(db *gorm.DB) *RunnerInstanceRepository {
	return &RunnerInstanceRepository{db: db}
}

// ConsumeEnrollToken resolves the group-level enroll token (valid = known +
// unexpired + name assertion holds; the token is NOT burned — 1:N allows
// repeated consumption inside the TTL window, each consumption enrolling one
// instance) and upserts the (target, clusterID) instance row with the fresh
// per-instance credential. Re-enrollment of a known cluster-id rotates that
// instance's credential atomically: the outgoing value parks in
// credential_prev, so a replica that lost its file but kept its identity can
// still authenticate through the grace window. Two dials racing on the same
// token each enroll their own cluster-id — the group token stays valid, so
// neither can burn the other.
func (r *RunnerInstanceRepository) ConsumeEnrollToken(token, expectName, clusterID, credential string) (*models.Target, *models.RunnerInstance, error) {
	var (
		tg   models.Target
		inst models.RunnerInstance
	)
	err := r.db.Transaction(func(tx *gorm.DB) error {
		q := tx.First(&tg, "enroll_token = ? AND enroll_token_expire_at > ?", token, time.Now())
		if expectName != "" {
			q = q.Where("name = ?", expectName)
		}
		if err := q.Error; err != nil {
			return err
		}
		if err := tx.First(&inst, "target_id = ? AND cluster_id = ?", tg.ID, clusterID).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			inst = models.RunnerInstance{
				TargetID:   tg.ID,
				ClusterID:  clusterID,
				Credential: &credential,
			}
			return tx.Create(&inst).Error
		}
		prev := inst.Credential
		res := tx.Model(&models.RunnerInstance{}).
			Where("id = ?", inst.ID).
			Updates(map[string]any{
				"credential":      credential,
				"credential_prev": prev,
			})
		if res.Error != nil {
			return res.Error
		}
		return tx.First(&inst, "id = ?", inst.ID).Error
	})
	if err != nil {
		return nil, nil, err
	}
	return &tg, &inst, nil
}

// GetInstanceByCredentialGrace resolves a credential against both live
// columns of runner_instances: credential first, then the rotation grace
// column credential_prev. grace=true means the runner is one rotation behind
// and the gateway must re-push the newest credential right after the
// handshake. The owning target row is returned alongside — every downstream
// handler is keyed by target.
func (r *RunnerInstanceRepository) GetInstanceByCredentialGrace(cred string) (*models.RunnerInstance, *models.Target, bool, error) {
	var inst models.RunnerInstance
	if err := r.db.First(&inst, "credential = ?", cred).Error; err != nil {
		if err := r.db.First(&inst, "credential_prev = ?", cred).Error; err != nil {
			return nil, nil, false, err
		}
		var tg models.Target
		if err := r.db.First(&tg, "id = ?", inst.TargetID).Error; err != nil {
			return nil, nil, false, err
		}
		return &inst, &tg, true, nil
	}
	var tg models.Target
	if err := r.db.First(&tg, "id = ?", inst.TargetID).Error; err != nil {
		return nil, nil, false, err
	}
	return &inst, &tg, false, nil
}

// GetInstanceByID fetches one instance row.
func (r *RunnerInstanceRepository) GetInstanceByID(id uuid.UUID) (*models.RunnerInstance, error) {
	var inst models.RunnerInstance
	if err := r.db.First(&inst, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &inst, nil
}

// RotateInstanceCredential swaps in a fresh per-instance credential in one
// conditional UPDATE: the outgoing value moves to credential_prev and
// credential takes the new value atomically, so a concurrent dial can never
// observe an intermediate state with neither credential. Returns the
// superseded value for ack fingerprint pairing at the service layer.
func (r *RunnerInstanceRepository) RotateInstanceCredential(id uuid.UUID, newCred string) (prevCred string, err error) {
	err = r.db.Transaction(func(tx *gorm.DB) error {
		var inst models.RunnerInstance
		if err := tx.First(&inst, "id = ?", id).Error; err != nil {
			return err
		}
		if inst.Credential == nil {
			return ErrEnrollTokenInvalid
		}
		prevCred = *inst.Credential
		res := tx.Model(&models.RunnerInstance{}).Where("id = ?", id).Updates(map[string]any{
			"credential":      newCred,
			"credential_prev": prevCred,
		})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	return prevCred, err
}

// ClearInstanceCredentialPrev nulls the grace column only while it still
// holds the expected value — a stale ack for an older rotation can never
// clear the entry a newer rotation just parked (the conditional UPDATE
// no-ops instead).
func (r *RunnerInstanceRepository) ClearInstanceCredentialPrev(id uuid.UUID, expectedPrev string) error {
	res := r.db.Model(&models.RunnerInstance{}).
		Where("id = ? AND credential_prev = ?", id, expectedPrev).
		Update("credential_prev", nil)
	return res.Error
}

// TouchInstanceHeartbeat records per-instance liveness (gateway dial /
// heartbeat frames). Best effort — the target-level heartbeat remains the
// console's online/offline source of truth.
func (r *RunnerInstanceRepository) TouchInstanceHeartbeat(id uuid.UUID) error {
	now := time.Now()
	res := r.db.Model(&models.RunnerInstance{}).
		Where("id = ?", id).
		Update("last_heartbeat_at", &now)
	return res.Error
}

// ListByTarget enumerates the instances of one target (console target detail,
// multi-replica observability).
func (r *RunnerInstanceRepository) ListByTarget(targetID uuid.UUID) ([]models.RunnerInstance, error) {
	var rows []models.RunnerInstance
	if err := r.db.Where("target_id = ?", targetID).Order("created_at").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
