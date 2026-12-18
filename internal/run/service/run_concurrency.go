package service

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/hub"
)

// activeRunPhases 是 O-41 的容量口径：占用同 pipeline 并发配额的非终态阶段。
// PendingQueue 自身不计——排队 run 不占坑，否则前序 run 终态后仍无空位可唤醒。
var activeRunPhases = []string{
	string(runnerapi.PipelineRunPending),
	string(runnerapi.PipelineRunRunning),
	string(runnerapi.PipelineRunWaitingApproval),
}

// DefaultRunConcurrencyLimit 是 O-41 排队口径的同 pipeline 最大活跃 run 数
// （上限 N），由 PipelineRunOptions.RunConcurrencyLimit 覆盖；<=0 视为未配置，
// 回落默认值。
const DefaultRunConcurrencyLimit = 4

func (s *PipelineRunService) concurrencyLimit() int {
	if s.runConcurrencyLimit > 0 {
		return s.runConcurrencyLimit
	}
	return DefaultRunConcurrencyLimit
}

// concurrencyPolicyOf resolves the pipeline's O-41 policy. A lookup failure
// propagates: the trigger fails loudly rather than silently bypassing the
// concurrency contract.
func (s *PipelineRunService) concurrencyPolicyOf(pipelineID uuid.UUID) (string, error) {
	p, err := s.pipelineRepo.GetByID(pipelineID)
	if err != nil {
		return "", fmt.Errorf("resolve pipeline %s concurrency policy: %w", pipelineID, err)
	}
	return p.ConcurrencyPolicy, nil
}

// guardConcurrency is the forbid branch's *advisory* pre-check (O-41): a
// capacity-occupying run rejects a new trigger with 409 before the trigger
// does any further work (spec assembly, seed rows).
//
// This is NOT the authoritative gate. The count runs outside the trigger
// transaction, so a concurrent trigger can insert an active run between the
// count and the insert — the authoritative decision is made again inside
// CreateRunWithQuota under the pipeline row lock (SELECT ... FOR UPDATE),
// which is where a racing trigger is actually rejected with
// ErrConcurrencyForbid. The two checks must both stay: this one is the cheap
// early exit for the common case, the transactional one is the correctness
// guarantee. Do not tighten the 409 message to a precise count — the number
// can be stale by the time the client reads it.
//
// allow/queue pass through — queue defers to shouldQueue at run assembly time.
func (s *PipelineRunService) guardConcurrency(pipelineID uuid.UUID, policy string) error {
	if policy != pipelinemodels.ConcurrencyForbid {
		return nil
	}
	n, err := s.repo.CountActiveByPipeline(pipelineID, activeRunPhases)
	if err != nil {
		return fmt.Errorf("count active runs for pipeline %s: %w", pipelineID, err)
	}
	if n >= 1 {
		return common.DomainErrorWithReasons(common.KindRun, http.StatusConflict, 2,
			"Pipeline Run Concurrency Forbidden",
			fmt.Sprintf("pipeline %s has an active run; concurrency policy 'forbid' rejects new triggers until they finish", pipelineID))
	}
	return nil
}

// shouldQueue reports whether a new run of the pipeline must land as
// PendingQueue (O-41): active runs already fill the concurrency limit N.
func (s *PipelineRunService) shouldQueue(pipelineID uuid.UUID) (bool, error) {
	n, err := s.repo.CountActiveByPipeline(pipelineID, activeRunPhases)
	if err != nil {
		return false, fmt.Errorf("count active runs for pipeline %s: %w", pipelineID, err)
	}
	return n >= int64(s.concurrencyLimit()), nil
}

// dispatchStateForRun derives the initial dispatch-job state for a run (O-41):
// a PendingQueue run gets a held job so the executor claim scan skips it
// until promotion flips it back to pending. Lookup failure falls back to
// pending rather than silently stranding a live run.
func (s *PipelineRunService) dispatchStateForRun(runID uuid.UUID) models.DispatchJobState {
	if s == nil || s.repo == nil {
		return models.DispatchJobPending
	}
	run, err := s.repo.GetByID(runID)
	if err != nil || run.Phase != runnerapi.PipelineRunPendingQueue {
		return models.DispatchJobPending
	}
	return models.DispatchJobHeld
}

// activeRunPhasesPlusQueued is the non-terminal phase set for the timeout
// reaper's guarded write: FindTimedOut treats PendingQueue rows as reclaimable
// too (the O-39 timeout counts from COALESCE(start_time, created_at)), so the
// write must accept the same rows the snapshot returned.
func activeRunPhasesPlusQueued() []string {
	return append([]string{string(runnerapi.PipelineRunPendingQueue)}, activeRunPhases...)
}

// SweepQueued promotes PendingQueue runs (O-41) as capacity frees: per
// pipeline, fill up to the concurrency limit N from the oldest queued runs.
// Promotion flips the run back to Pending and releases its held dispatch job
// so the executor claim scan picks it up unchanged. The promotion itself is a phase-guarded CAS on PendingQueue: a
// cancel that won the race first keeps its Cancelled outcome, and the sweeper
// never resurrects it. Per-run failures are logged and swallowed —
// housekeeping must never take the trigger path down.
func (s *PipelineRunService) SweepQueued(_ context.Context) error {
	queued, err := s.repo.FindQueued(1000)
	if err != nil {
		return err
	}
	byPipeline := map[uuid.UUID][]models.PipelineRun{}
	for _, r := range queued {
		byPipeline[r.PipelineID] = append(byPipeline[r.PipelineID], r)
	}
	for pid, runs := range byPipeline {
		n, err := s.repo.CountActiveByPipeline(pid, activeRunPhases)
		if err != nil {
			applog.Warnf("queued-run sweep: count active pipeline=%s: %v", pid, err)
			continue
		}
		capacity := int64(s.concurrencyLimit()) - n
		for i := 0; i < len(runs) && capacity > 0; i++ {
			run := runs[i]
			promoted := false
			if cas, ok := s.repo.(phaseCASStore); ok {
				rows, uerr := cas.TransitionPhase(run.ID,
					[]string{string(runnerapi.PipelineRunPendingQueue)},
					runnerapi.PipelineRunPending, "", nil)
				if uerr != nil {
					applog.Warnf("queued-run sweep: promote run=%s: %v", run.ID, uerr)
					continue
				}
				if rows == 0 {
					continue // cancelled while queued — the cancel owns the row
				}
				promoted = true
			} else {
				run.Phase = runnerapi.PipelineRunPending
				if err := s.repo.Update(&run); err != nil {
					applog.Warnf("queued-run sweep: promote run=%s: %v", run.ID, err)
					continue
				}
				promoted = true
			}
			if !promoted {
				continue
			}
			if _, err := s.dispatchRepo.ReleaseHeld(run.ID); err != nil {
				// Roll the promotion back so the next sweep retries the whole
				// transition instead of leaving a Pending run behind a held
				// job nothing will ever deliver.
				if cas, ok := s.repo.(phaseCASStore); ok {
					if _, rerr := cas.TransitionPhase(run.ID,
						[]string{string(runnerapi.PipelineRunPending)},
						runnerapi.PipelineRunPendingQueue, "", nil); rerr != nil {
						applog.Warnf("queued-run sweep: promotion rollback failed run=%s: %v", run.ID, rerr)
					}
				}
				applog.Warnf("queued-run sweep: release held job run=%s: %v", run.ID, err)
				continue
			}
			s.wakeExecutor()
			capacity--
			applog.Infof("queued-run sweep: promoted run=%s pipeline=%s", run.ID, pid)
		}
	}
	return nil
}
