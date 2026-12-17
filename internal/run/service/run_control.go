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

	// The executor track has no runner to relay cancel to. Retire any active
	// segment row so it cannot be re-launched/reaped, then make Cancelled the
	// hub-owned terminal phase. Physical Job cleanup stays with the executor's
	// terminal cleanup / TTL backstop.
	// Stop any in-progress canary polling for this run.
	s.StopRollouts(runID)
	active, err := s.dispatchRepo.ListActiveApplyByRun(runID)
	if err != nil {
		return fmt.Errorf("cancel: list active segments for run %s: %w", runID, err)
	}
	for i := range active {
		if err := s.dispatchRepo.MarkDead(active[i].ID, "cancelled by "+operator); err != nil {
			applog.Warnf("run: retire segment %s on cancel: %v", active[i].ID, err)
		}
	}
	if err := s.setRunPhase(run, runnerapi.PipelineRunCancelled, "cancelled by "+operator); err != nil {
		return err
	}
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

	// The executor track reruns by resetting hub task rows and enqueueing one
	// resume segment; no TaskRun CR is deleted/rebuilt.
	// A rerun rebuilds task rows; retire any rollout pollers from the old
	// generation so a stale canary cannot write onto revived tasks.
	s.StopRollouts(runID)
	apply, aerr := s.latestApply(runID)
	if aerr != nil {
		return aerr
	}
	blocked := rerunClosure(&apply.Spec, taskName)
	rows, terr := s.taskRepo.ListByPipelineRunID(runID)
	if terr != nil {
		return fmt.Errorf("rerun: list task runs: %w", terr)
	}
	resume := make([]string, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		switch {
		case blocked[row.TaskName]:
			row.Phase = runnerapi.TaskRunPending
			row.Message = "rerun requested by " + operator
			if row.TaskName == taskName {
				row.RetryCount++
			}
			if uerr := s.taskRepo.Upsert(row); uerr != nil {
				return fmt.Errorf("rerun: reset task %s: %w", row.TaskName, uerr)
			}
		case row.Phase == runnerapi.TaskRunSucceeded:
			resume = append(resume, row.TaskName)
		}
	}
	active, lerr := s.dispatchRepo.ListActiveApplyByRun(runID)
	if lerr != nil {
		return fmt.Errorf("rerun: list active segments: %w", lerr)
	}
	for i := range active {
		_ = s.dispatchRepo.MarkDead(active[i].ID, "superseded by rerun of "+taskName)
	}
	if perr := s.setRunPhase(run, runnerapi.PipelineRunRunning, "rerun requested by "+operator); perr != nil {
		return perr
	}
	if eerr := s.enqueueSegment(run, apply, resume); eerr != nil {
		return eerr
	}
	if s.generationStore != nil {
		_ = s.generationStore.MarkAwaitingGeneration(runID, taskName, operator)
	}
	return nil
}

// rerunClosure returns the task and every transitive dependent in declared
// spec order. Rerunning a node must also rewind its downstream because their
// prior success was causally built on the old result.
func rerunClosure(spec *runnerapi.PipelineRunSpec, taskName string) map[string]bool {
	blocked := map[string]bool{taskName: true}
	for changed := true; changed; {
		changed = false
		for _, t := range spec.Tasks {
			if blocked[t.Name] {
				continue
			}
			for _, dep := range t.DependsOn {
				if blocked[dep] {
					blocked[t.Name] = true
					changed = true
					break
				}
			}
		}
	}
	return blocked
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
