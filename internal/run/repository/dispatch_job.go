package repository

import (
	"context"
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

// MarkDispatching claims a job for delivery, incrementing its attempt count.
// It only claims when the job is still pending/failed, so concurrent callers
// (reconnect + sweeper) collapse to a single delivery. Returns the number of
// rows actually updated (0 == already claimed by another caller).
func (r *DispatchJobRepository) MarkDispatching(id uuid.UUID) (int64, error) {
	res := r.DB.Model(&models.DispatchJob{}).
		Where("id = ? AND state IN (?, ?)", id, models.DispatchJobPending, models.DispatchJobFailed).
		Updates(map[string]any{
			"state":      models.DispatchJobDispatching,
			"attempts":   gorm.Expr("attempts + 1"),
			"claimed_at": gorm.Expr("now()"),
		})
	return res.RowsAffected, res.Error
}

// MarkLaunched records a successful executor handoff: the Job is running
// against the target and the row parks in dispatched with its pod reference
// until the segment-done callback retires it, or the executor's liveness
// probe finds the Job gone and reclaims the row (hub#113).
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

// ListStaleDispatched returns dispatched rows not updated since cutoff. The
// executor probes each one's Job and reclaims only those whose Job is gone
// (hub#113): dispatched is the normal resting state of a running Job, so
// staleness alone is never a reason to fail the row.
func (r *DispatchJobRepository) ListStaleDispatched(cutoff time.Time) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("state = ? AND exec_pod_ref <> '' AND updated_at < ?", models.DispatchJobDispatched, cutoff).
		Order("updated_at asc").Limit(200).Find(&jobs).Error
	return jobs, err
}

// TouchDispatched refreshes updated_at on a dispatched row whose Job was
// confirmed alive, spacing out the next liveness probe by one sweep period.
func (r *DispatchJobRepository) TouchDispatched(_ context.Context, id uuid.UUID) error {
	return r.DB.Model(&models.DispatchJob{}).
		Where("id = ? AND state = ?", id, models.DispatchJobDispatched).
		Update("updated_at", time.Now()).Error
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

// ListPendingExec returns the execution rows the in-hub executor may claim:
// pending rows stamped with an exec kind, plus failed rows whose backoff has
// elapsed. The executor owns the whole exec-row lifecycle, retry included;
// MarkDispatching accepts both states so the claim CAS needs no change and
// the attempt budget is preserved across retries.
func (r *DispatchJobRepository) ListPendingExec(limit int) ([]models.DispatchJob, error) {
	var jobs []models.DispatchJob
	err := r.DB.Where("exec_kind IN (?, ?) AND (state = ? OR (state = ? AND next_retry_at <= ?))",
		models.ExecKindKubernetes, models.ExecKindVM,
		models.DispatchJobPending, models.DispatchJobFailed, time.Now()).
		Order("created_at asc").Limit(limit).Find(&jobs).Error
	return jobs, err
}

// CountActiveExec returns how many execution rows this cluster currently has
// in flight (dispatching or dispatched). The executor uses it as the
// concurrency denominator so the gate survives multi-replica deployments and
// hub restarts: the number lives in the table, not in process memory, so a
// terminal frame processed by another replica releases capacity for everyone
// and a crashed instance leaves no leaked slot. Reads the state index.
func (r *DispatchJobRepository) CountActiveExec() (int64, error) {
	var n int64
	err := r.DB.Model(&models.DispatchJob{}).
		Where("exec_kind IN (?, ?) AND state IN (?, ?)",
			models.ExecKindKubernetes, models.ExecKindVM,
			models.DispatchJobDispatching, models.DispatchJobDispatched).
		Count(&n).Error
	return n, err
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

// ReleaseHeld flips a held (O-41 queued) job back to pending so the executor
// claims it once the run is promoted to Pending. Returns the number of rows
// changed (0 if the job was not held, e.g. already released).
func (r *DispatchJobRepository) ReleaseHeld(pipelineRunID uuid.UUID) (int64, error) {
	res := r.DB.Model(&models.DispatchJob{}).
		Where("pipeline_run_id = ? AND state = ?", pipelineRunID, models.DispatchJobHeld).
		Update("state", models.DispatchJobPending)
	return res.RowsAffected, res.Error
}
