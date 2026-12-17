package repository

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// DispatchJobRepository is the durable store behind the dispatch queue. It
// tracks every attempt to deliver a PipelineRun spec to a Runner, so delivery
// survives a temporarily-offline target and is retried on reconnect / backoff.
type DispatchJobRepository struct{ DB *gorm.DB }

func NewDispatchJobRepository(db *gorm.DB) *DispatchJobRepository {
	return &DispatchJobRepository{DB: db}
}

func (r *DispatchJobRepository) Create(j *models.DispatchJob) error {
	return r.DB.Create(j).Error
}

func (r *DispatchJobRepository) GetByID(id uuid.UUID) (*models.DispatchJob, error) {
	var j models.DispatchJob
	if err := r.DB.First(&j, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &j, nil
}

// ListPendingByTarget returns jobs still needing delivery for a target
// (pending or failed-but-due), ordered oldest-first, for redelivery when a
// Runner (re)connects.
func (r *DispatchJobRepository) ListPendingByTarget(targetID uuid.UUID) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("target_id = ? AND state IN (?, ?)", targetID, models.DispatchJobPending, models.DispatchJobFailed).
		Order("created_at asc").Find(&jobs).Error
	return jobs, err
}

// MarkDispatching claims a job for delivery, incrementing its attempt count.
// It only claims when the job is still pending/failed, so concurrent callers
// (reconnect + sweeper) collapse to a single delivery. Returns the number of
// rows actually updated (0 == already claimed by another caller).
func (r *DispatchJobRepository) MarkDispatching(id uuid.UUID) (int64, error) {
	res := r.DB.Model(&models.DispatchJob{}).
		Where("id = ? AND state IN (?, ?)", id, models.DispatchJobPending, models.DispatchJobFailed).
		Updates(map[string]any{
			"state":    models.DispatchJobDispatching,
			"attempts": gorm.Expr("attempts + 1"),
		})
	return res.RowsAffected, res.Error
}

func (r *DispatchJobRepository) MarkDispatched(id uuid.UUID) error {
	return r.DB.Model(&models.DispatchJob{}).
		Where("id = ?", id).
		Updates(map[string]any{"state": models.DispatchJobDispatched, "last_error": "", "next_retry_at": nil}).
		Error
}

// MarkLaunched records a successful executor handoff: the Job is running
// against the target and the row parks in dispatched with its pod reference
// until the callback drives the run to a terminal phase (cleanup) or the
// reaper reclaims it.
func (r *DispatchJobRepository) MarkLaunched(id uuid.UUID, podRef string) error {
	return r.DB.Model(&models.DispatchJob{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"state":         models.DispatchJobDispatched,
			"exec_pod_ref":  podRef,
			"last_error":    "",
			"next_retry_at": nil,
		}).Error
}

// MarkPending releases a claimed job back to pending without consuming the
// retry budget: ErrNoRunner (target offline) is "no route right now", not a
// delivery failure — the reconnect drain (DrainTarget) redelivers it, so the
// job must never age into dead on account of the target being offline
// (ADR-002 decision A). last_error is kept for observability; next_retry_at
// is cleared since pending jobs are not swept.
func (r *DispatchJobRepository) MarkPending(id uuid.UUID) error {
	// Roll the attempt counter back: MarkDispatching increments on every CAS
	// win, but ErrNoRunner is "no route right now" (offline = queued, ADR-002
	// decision A) — an offline round must not consume the retry budget, only
	// genuine delivery failures (MarkFailed) may. Without the rollback, a
	// flapping target accumulates attempts across offline rounds and one real
	// transient failure can age the job into dead prematurely.
	return r.DB.Model(&models.DispatchJob{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"state":         models.DispatchJobPending,
			"next_retry_at": nil,
			"attempts":      gorm.Expr("GREATEST(attempts - 1, 0)"),
		}).Error
}

func (r *DispatchJobRepository) MarkFailed(id uuid.UUID, lastErr string, nextRetryAt time.Time) error {
	return r.DB.Model(&models.DispatchJob{}).
		Where("id = ?", id).
		Updates(map[string]any{"state": models.DispatchJobFailed, "last_error": lastErr, "next_retry_at": nextRetryAt}).
		Error
}

// MarkDead retires a job whose retries are exhausted.
func (r *DispatchJobRepository) MarkDead(id uuid.UUID, lastErr string) error {
	return r.DB.Model(&models.DispatchJob{}).
		Where("id = ?", id).
		Updates(map[string]any{"state": models.DispatchJobDead, "last_error": lastErr, "next_retry_at": nil}).
		Error
}

// MarkCompleted is the terminal mark for an execution segment whose runner Job
// reported segment-done. The pod ref is intentionally preserved so the
// executor's cleanup path can still delete the base-cluster Job and Secret.
func (r *DispatchJobRepository) MarkCompleted(id uuid.UUID) error {
	return r.DB.Model(&models.DispatchJob{}).
		Where("id = ?", id).
		Updates(map[string]any{"state": models.DispatchJobCompleted, "last_error": "", "next_retry_at": nil}).
		Error
}

// MarkCompletedIfActive retires a finished segment only when this caller is
// the first to observe its segment-done frame. The state predicate is a
// database CAS across hub replicas: duplicate frames can land on different
// pods, and only the winner may re-enter the orchestrator. RowsAffected=0
// means another replica already retired the segment (or it was cancelled).
func (r *DispatchJobRepository) MarkCompletedIfActive(id uuid.UUID) (int64, error) {
	res := r.DB.Model(&models.DispatchJob{}).
		Where("id = ? AND state IN ?", id, []models.DispatchJobState{
			models.DispatchJobPending,
			models.DispatchJobHeld,
			models.DispatchJobDispatching,
			models.DispatchJobDispatched,
		}).
		Updates(map[string]any{"state": models.DispatchJobCompleted, "last_error": "", "next_retry_at": nil})
	return res.RowsAffected, res.Error
}

// ListActiveApplyByRun returns apply rows that can still launch or are still
// executing for a run. The orchestrator uses it as the active-segment guard:
// one segment per run at a time, so duplicate status frames cannot enqueue a
// second Job while the first is pending/launched.
func (r *DispatchJobRepository) ListActiveApplyByRun(pipelineRunID uuid.UUID) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("pipeline_run_id = ? AND kind = 'apply' AND state IN ?", pipelineRunID,
		[]models.DispatchJobState{
			models.DispatchJobPending,
			models.DispatchJobHeld,
			models.DispatchJobDispatching,
			models.DispatchJobDispatched,
		}).Order("created_at asc").Find(&jobs).Error
	return jobs, err
}

// ListDueRetry returns failed jobs whose backoff has elapsed, oldest-next due first.
func (r *DispatchJobRepository) ListDueRetry(now time.Time) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("state = ? AND next_retry_at <= ?", models.DispatchJobFailed, now).
		Order("next_retry_at asc").Find(&jobs).Error
	return jobs, err
}

// ListStaleDispatching returns jobs stuck in dispatching with no state change
// since cutoff: the hub won the delivery CAS but died (or lost the outcome)
// before MarkDispatched/MarkFailed landed. Nothing else re-examines the
// dispatching state, so without this scan a crash window loses the job forever.
func (r *DispatchJobRepository) ListStaleDispatching(cutoff time.Time) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("state = ? AND updated_at < ?", models.DispatchJobDispatching, cutoff).
		Order("updated_at asc").Find(&jobs).Error
	return jobs, err
}

// ListStaleDispatched returns dispatched jobs with no state change since
// cutoff. Dispatched means "handed off", not "applied": a claim response lost
// in transit, a WS write into a dead TCP peer, or a runner that went offline
// right after the handoff all leave the run parked in its pre-apply phase
// forever (neither claim nor reconnect drain re-examines dispatched jobs).
func (r *DispatchJobRepository) ListStaleDispatched(cutoff time.Time) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("state = ? AND updated_at < ?", models.DispatchJobDispatched, cutoff).
		Order("updated_at asc").Find(&jobs).Error
	return jobs, err
}

// ListPending returns offline-released jobs waiting for a delivery route,
// oldest-first, capped at limit. Feeds the pending-delivery pump: the gateway
// connection registry is per-pod, so when the trigger-time push lands on a
// replica that does not hold the target's connection, the connection-owning
// replica must pick the job up promptly instead of leaving it to the Runner's
// claim poll.
func (r *DispatchJobRepository) ListPending(limit int) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("state = ? AND (exec_kind IS NULL OR exec_kind = '')", models.DispatchJobPending).
		Order("created_at asc").Limit(limit).Find(&jobs).Error
	return jobs, err
}

// ListPendingExec returns pending execution rows (in-hub executor queue:
// exec_kind set), oldest-first, capped at limit. The WS delivery pump and
// the executor CAS loop share the dispatch_jobs table but never contend:
// each consumer filters on its own row shape and MarkDispatching collapses
// any residual race to a single winner.
func (r *DispatchJobRepository) ListPendingExec(limit int) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("state = ? AND exec_kind IN (?, ?)", models.DispatchJobPending,
		models.ExecKindKubernetes, models.ExecKindVM).
		Order("created_at asc").Limit(limit).Find(&jobs).Error
	return jobs, err
}

// LatestByRun returns the most recently created dispatch job for a run, used by
// Redispatch to copy the last payload for a retry. Only apply jobs qualify:
// control-command jobs (approve / rollout / rerun / cancel) share the table
// but must never be replayed as a run spec.
func (r *DispatchJobRepository) LatestByRun(pipelineRunID uuid.UUID) (*models.DispatchJob, error) {
	var j models.DispatchJob
	if err := r.DB.Order("created_at desc").
		First(&j, "pipeline_run_id = ? AND kind = 'apply'", pipelineRunID).Error; err != nil {
		return nil, err
	}
	return &j, nil
}

// ReleaseHeld flips a held (O-41 queued) job back to pending so the sweeper or
// DrainTarget delivers it once the run is promoted to Pending. Returns the number
// of rows changed (0 if the job was not held, e.g. already delivered).
func (r *DispatchJobRepository) ReleaseHeld(pipelineRunID uuid.UUID) (int64, error) {
	res := r.DB.Model(&models.DispatchJob{}).
		Where("pipeline_run_id = ? AND state = ?", pipelineRunID, models.DispatchJobHeld).
		Update("state", models.DispatchJobPending)
	return res.RowsAffected, res.Error
}
