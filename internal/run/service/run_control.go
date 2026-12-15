package service

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// ErrRunTerminal is returned when an operator asks to cancel a run that has
// already reached a terminal phase. It is a coded *APIError so the HTTP layer
// maps it to 409 (returned unwrapped — toAPIError type-asserts, it does not
// unwrap), keeping a finished outcome from ever being rewritten.
var ErrRunTerminal = common.DomainErrorWithReasons(
	common.KindRun, http.StatusConflict, 1,
	"Run has already finished",
	"only a Pending / PendingQueue / Running / WaitingApproval run can be cancelled",
)

// errApprovalAlreadyDecided is returned when a decision loses the Pending CAS
// against a concurrent writer (a human decision or the timeout sweep). Coded
// 409 so the HTTP layer maps it without a generic 500; on the transactional
// decision path it rolls the enqueue back with the audit intact.
var errApprovalAlreadyDecided = common.DomainErrorWithReasons(
	common.KindRun, http.StatusConflict, 4,
	"Approval already decided",
	"the approval was decided by a concurrent writer (human decision or timeout sweep); reload before retrying",
)

// ErrRunnerOffline is returned when the runner's WebSocket connection is not
// held by the replica serving the request. The connection registry is per-pod
// state (see gateway.HubServer.HasLocalConn): with the hub behind multiple
// replicas, a control-plane command (cancel / rerun / approve / rollout
// control) landing on a connection-less replica yields ErrNoRunner until the
// WS-affinity backlog lands. It maps to 503 so clients retry a transient
// routing condition instead of reading it as a server bug (bare 500).
var ErrRunnerOffline = common.DomainErrorWithReasons(
	common.KindRun, http.StatusServiceUnavailable, 3,
	"Runner connection not held by this replica",
	"the runner WebSocket may live on another hub replica or be offline; retry shortly",
)

// CancelRun asks the Runner owning the run to stop it: mark the PipelineRun
// Cancelled and tear down its in-flight TaskRuns so no further work runs. The
// Hub records the new phase when the Runner streams the resulting status
// update back (ApplyStatus) — this method only brokers the command, exactly
// like Approve / ControlRollout.
func (s *PipelineRunService) CancelRun(ctx context.Context, runID uuid.UUID, operator string) error {
	run, err := s.repo.GetByID(runID)
	if err != nil {
		return fmt.Errorf("run %s not found: %w", runID, err)
	}

	// O-41：排队 run 尚未派发、无 runner 侧在途工作，取消为 hub 侧本地终态
	// —— 置 Cancelled + 退役 held dispatch job（否则 run 卡队列或唤醒后
	// 仍被投递）。The phase write is a PendingQueue-guarded CAS: when the
	// promotion sweep wins the race, this reloads and falls through to the
	// active-run path below instead of overwriting the promotion.
	if run.Phase == runnerapi.PipelineRunPendingQueue {
		cancelled := false
		if cas, ok := s.repo.(phaseCASStore); ok {
			now := time.Now()
			rows, uerr := cas.TransitionPhase(run.ID,
				[]string{string(runnerapi.PipelineRunPendingQueue)},
				runnerapi.PipelineRunCancelled, "cancelled while queued", &now)
			if uerr != nil {
				return uerr
			}
			cancelled = rows > 0
		} else {
			run.Phase = runnerapi.PipelineRunCancelled
			now := time.Now()
			run.CompletionTime = &now
			run.Message = "cancelled while queued"
			if err := s.repo.Update(run); err != nil {
				return err
			}
			cancelled = true
		}
		if cancelled {
			if err := s.dispatchRepo.MarkDead(run.ID, "cancelled while queued"); err != nil {
				applog.Warnf("run: retire held job of queued-cancelled run %s: %v", runID, err)
			}
			applog.Infof("run: queued run %s cancelled by %s (hub-side)", runID, operator)
			return nil
		}
		// Lost the race to the promotion sweep: reload and treat the run as
		// an active one below.
		run, err = s.repo.GetByID(runID)
		if err != nil {
			return fmt.Errorf("run %s not found: %w", runID, err)
		}
	}

	switch run.Phase {
	case runnerapi.PipelineRunPending,
		runnerapi.PipelineRunRunning,
		runnerapi.PipelineRunWaitingApproval:
		// cancellable
	default:
		return ErrRunTerminal
	}

	payload := &runnerapi.CancelPipelineRunPayload{
		PipelineRunName: run.CRName,
		Namespace:       run.CRNamespace,
		Operator:        operator,
	}
	// Durable queue: the cancel intent survives this replica not holding the
	// target's WebSocket; the connection-owning replica's pump delivers it.
	// The cancel annotation on the PipelineRun CR is idempotent, so even a
	// re-delivered cancel is a harmless rewrite.
	if err := s.enqueueControlJob(ctx, run, models.DispatchKindCancel, payload); err != nil {
		return err
	}
	applog.Infof("run: cancel dispatched for run %s by %s", runID, operator)
	return nil
}

// RerunTask asks the Runner owning the run to re-run a single task (and, on
// the Runner, every downstream task that depends on it) without re-dispatching
// the whole PipelineRun — the surgical counterpart to Redispatch. The Runner
// half (MessageRerunTask + RerunHandler) was already in place; this wires the
// Hub side so an operator can actually trigger it (backlog C-07).
func (s *PipelineRunService) RerunTask(ctx context.Context, runID uuid.UUID, taskName, operator string) error {
	if taskName == "" {
		return fmt.Errorf("rerun needs a task name")
	}
	run, err := s.repo.GetByID(runID)
	if err != nil {
		return fmt.Errorf("run %s not found: %w", runID, err)
	}
	// Validates the task actually belongs to this run (mirrors the
	// precondition check ControlRollout does for release tasks).
	if _, err := s.taskRepo.GetByRunAndTaskName(runID, taskName); err != nil {
		return fmt.Errorf("task %q is not part of run %s: %w", taskName, runID, err)
	}

	// D4: revive the terminal run so the rebuilt TaskRun's status frames are
	// no longer absorbed by the terminal-state guard (ApplyStatusFrame n==0
	// skips the whole Tasks loop). CAS on the terminal phases mirrors the
	// runner's applyRerunReviveIntent (Failed/Succeeded → Running); rows:0 means
	// a concurrent rerun/Cancel already moved the run — surface a 409 rather
	// than dispatching a rerun whose frames would be dropped.
	if cas, ok := s.repo.(phaseCASStore); ok {
		n, uerr := cas.TransitionPhase(runID,
			[]string{string(runnerapi.PipelineRunFailed), string(runnerapi.PipelineRunSucceeded)},
			runnerapi.PipelineRunRunning, "rerun requested by "+operator, nil)
		if uerr != nil {
			return fmt.Errorf("revive run %s for rerun: %w", runID, uerr)
		}
		if n == 0 {
			return common.DomainErrorWithReasons(common.KindRun, http.StatusConflict, 5,
				"run phase changed concurrently; retry the rerun")
		}
	}

	// D4 generation boundary: archive the outgoing generation of the target
	// task (with operator attribution) and flag the row as awaiting a fresh
	// CR UID. The ApplyStatus gate uses this to discard stale tail frames.
	// Best-effort: if archiving fails, the rerun still proceeds; reflux falls
	// back to UID-diff archiving in SaveStatus.
	if s.generationStore != nil {
		if err := s.generationStore.MarkAwaitingGeneration(runID, taskName, operator); err != nil {
			applog.Warnf("run: mark awaiting generation failed for run %s task %s: %v", runID, taskName, err)
		}
	}

	payload := &runnerapi.RerunTaskPayload{
		PipelineRunName: run.CRName,
		TaskName:        taskName,
		Operator:        operator,
	}
	// D6: mint a fresh per-run token so the rebuilt TaskRun does not inherit
	// the first generation's dead/expiring token. A mint failure fails the
	// rerun outright — no legacy fallback to the old token (there is no
	// released runner to stay compatible with). A nil minter means "not wired"
	// (unit-test fakes) and simply leaves the token empty.
	if s.runTokenMinter != nil {
		tok, err := s.runTokenMinter.Mint(runID, time.Now())
		if err != nil {
			return fmt.Errorf("rerun %s: mint run token: %w", runID, err)
		}
		payload.RunToken = tok
	}
	// Durable queue: rerun survives replica/connection mismatches. The
	// runner's rerun is a single atomic delete+recreate of the target
	// TaskRun, and re-delivery after the recreated TaskRun reports in would
	// re-run it — the stale-dispatching reaper window makes this possible but
	// astronomically rare; accepted (same trade-off as the apply path).
	if err := s.enqueueControlJob(ctx, run, models.DispatchKindRerun, payload); err != nil {
		return err
	}
	applog.Infof("run: task rerun dispatched for run %s task %q by %s", runID, taskName, operator)
	return nil
}

// TaskAttempts returns the archived generations of one DAG node, oldest first.
// The live TaskRun row (current generation) is intentionally excluded — it is
// returned by the normal task endpoints. Used by the console "execution history"
// view to render "attempt #N" alongside each archived snapshot.
func (s *PipelineRunService) TaskAttempts(runID uuid.UUID, taskName string) ([]models.TaskRunAttempt, error) {
	if s.generationStore == nil {
		return nil, nil
	}
	tr, err := s.taskRepo.GetByRunAndTaskName(runID, taskName)
	if err != nil {
		return nil, err
	}
	return s.generationStore.ListAttempts(tr.ID)
}
