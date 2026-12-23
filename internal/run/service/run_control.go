package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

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
	if run.Phase == models.PipelineRunPendingQueue {
		cancelled := false
		if cas, ok := s.repo.(phaseCASStore); ok {
			now := time.Now()
			rows, uerr := cas.TransitionPhase(run.ID,
				[]string{string(models.PipelineRunPendingQueue)},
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
			// The held row is keyed by pipeline_run_id, not by its own id;
			// MarkDead matches on dispatch_jobs.id and would silently hit
			// zero rows here, stranding the held row forever.
			held, herr := s.dispatchRepo.ListActiveApplyByRun(run.ID)
			if herr != nil {
				applog.Warnf("run: list held jobs of queued-cancelled run %s: %v", runID, herr)
			}
			for i := range held {
				if err := s.dispatchRepo.MarkDead(held[i].ID, "cancelled while queued"); err != nil {
					applog.Warnf("run: retire held job %s of queued-cancelled run %s: %v", held[i].ID, runID, err)
				}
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
	// The cancel write must be observed: setRunPhase swallows a lost CAS
	// (the right behaviour for orchestrator advances, which are
	// idempotent), but an operator's cancel that loses to a concurrent
	// terminal transition must not report success for a run that is not
	// Cancelled. TransitionPhase returns the row count we need.
	var cancelled bool
	if cas, ok := s.repo.(phaseCASStore); ok {
		now := time.Now()
		rows, uerr := cas.TransitionPhase(run.ID,
			[]string{string(runnerapi.PipelineRunPending), string(runnerapi.PipelineRunRunning), string(runnerapi.PipelineRunWaitingApproval)},
			runnerapi.PipelineRunCancelled, "cancelled by "+operator, &now)
		if uerr != nil {
			return fmt.Errorf("cancel: transition run %s: %w", runID, uerr)
		}
		cancelled = rows > 0
	} else {
		if err := s.setRunPhase(run, runnerapi.PipelineRunCancelled, "cancelled by "+operator); err != nil {
			return err
		}
		cancelled = true
	}
	if !cancelled {
		// Lost the race: the run reached a terminal phase on its own.
		fresh, gerr := s.repo.GetByID(runID)
		if gerr != nil {
			return gerr
		}
		return common.DomainErrorWithReasons(common.KindRun, http.StatusConflict, 1,
			"Run has already finished",
			fmt.Sprintf("run %s reached %s before the cancel landed; reload before retrying", runID, fresh.Phase))
	}
	// The run row is Cancelled; mirror that onto its task rows so the console
	// does not show a task as Running under a cancelled run. Only rows that
	// never settled move — a task that already succeeded keeps its outcome.
	if store, ok := s.taskRepo.(taskCancelStore); ok {
		if n, cerr := store.CancelActive(runID, operator); cerr != nil {
			applog.Warnf("run: cancel task rows for run %s: %v (run row already Cancelled)", runID, cerr)
		} else if n > 0 {
			applog.Infof("run: cancel marked %d in-flight task(s) of run %s", n, runID)
		}
	}
	return nil
}

// RerunTask re-runs a single task (and every downstream task that depends on
// it) without re-dispatching the whole PipelineRun — the surgical
// counterpart to Redispatch. The executor track reruns by archiving each
// affected task row, resetting it to Pending and enqueueing one resume
// segment; no task Job is deleted by hub, the exec body creates a fresh one
// (named after the new segment) for every Pending row it sees.
//
// useLatestConfig picks which values the rerun executes with. false reuses
// the trigger-time spec verbatim (the common "retry after a transient
// failure" case). true re-reads the bound environment's current overrides
// and rebuilds the spec from the pipeline's present definition, so edits
// made to the config (or the pipeline) since the trigger take effect; the
// run row is re-pinned to that config version. A rerun that cannot honour
// the request (no bound environment, no config document, pinner not wired)
// is rejected up front rather than silently falling back.
func (s *PipelineRunService) RerunTask(ctx context.Context, runID uuid.UUID, taskName, operator string, useLatestConfig bool) error {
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
	// Only a Failed run (or a live one) can host a rerun. Cancelled and
	// Succeeded are terminal outcomes a rerun must not rewrite: a cancelled
	// run stays cancelled, and a succeeded run has nothing to redo.
	switch run.Phase {
	case runnerapi.PipelineRunFailed, runnerapi.PipelineRunRunning, runnerapi.PipelineRunWaitingApproval:
	default:
		return ErrRunTerminal
	}

	// A latest-config rerun needs a bound environment with a config document.
	// Resolved before any CAS so a rejected request leaves the run untouched.
	var refreshed *refreshedConfig
	if useLatestConfig {
		refreshed, err = s.refreshRunConfig(run)
		if err != nil {
			return err
		}
	}

	// One live segment per run. A live run (Running / WaitingApproval) that
	// already has an active segment — a previous rerun still in flight, or a
	// resume segment not yet done — cannot host another rerun: the second
	// would race the first for the same task rows. A Failed run is exempt:
	// its status frame has already landed, and the segment-done frame that
	// retires the dispatch row follows within milliseconds; rejecting here
	// would turn that window into a spurious 409. The check is read-only; the
	// admission CAS below closes the window between two concurrent requests.
	if run.Phase != runnerapi.PipelineRunFailed {
		if active, aerr := s.dispatchRepo.ListActiveApplyByRun(runID); aerr != nil {
			return fmt.Errorf("rerun: list active segments: %w", aerr)
		} else if len(active) > 0 {
			return common.DomainErrorWithReasons(common.KindRun, http.StatusConflict, 1,
				"Run already has an active segment",
				fmt.Sprintf("run %s is executing segment %s; wait for it to finish before rerunning", runID, active[0].ID))
		}
	}

	// Admission CAS on the run row. Two concurrent reruns both read the same
	// phase above and both pass the switch; without this only the one whose
	// UPDATE lands first proceeds, the other gets a 409. For a Failed run the
	// same CAS also reopens it to Pending (a terminal phase is absorbing, so
	// the resume segment's frames would otherwise be dropped).
	from := []string{string(run.Phase)}
	to := run.Phase
	if run.Phase == runnerapi.PipelineRunFailed {
		to = runnerapi.PipelineRunPending
	}
	cas, ok := s.repo.(phaseCASStore)
	if !ok {
		return fmt.Errorf("rerun: run store lacks phase CAS; rerun admission is unsupported")
	}
	if n, uerr := cas.TransitionPhase(run.ID, from, to, "rerun requested by "+operator, nil); uerr != nil {
		return fmt.Errorf("rerun: reopen failed run %s: %w", runID, uerr)
	} else if n == 0 {
		fresh, gerr := s.repo.GetByID(runID)
		if gerr != nil {
			return gerr
		}
		return common.DomainErrorWithReasons(common.KindRun, http.StatusConflict, 1,
			"Run phase changed before the rerun landed",
			fmt.Sprintf("run %s is %s; reload before retrying", runID, fresh.Phase))
	}
	run.Phase = to

	// A rerun rebuilds task rows; retire any rollout pollers from the old
	// generation so a stale canary cannot write onto revived tasks.
	s.StopRollouts(runID)
	apply, aerr := s.latestApply(runID)
	if aerr != nil {
		return aerr
	}
	if refreshed != nil {
		// The rebuilt spec replaces the trigger-time one for this and every
		// later segment; the task set is re-derived from it below.
		apply.Spec = *refreshed.spec
		apply.ResumeFrom = nil
	}
	blocked := rerunClosure(&apply.Spec, taskName)
	rows, terr := s.taskRepo.ListByPipelineRunID(runID)
	if terr != nil {
		return fmt.Errorf("rerun: list task runs: %w", terr)
	}
	// The outgoing segment is the one every archived row is attributed to:
	// the latest apply row, which is the segment that produced the current
	// task state. Resolved before the resume segment is enqueued so it is
	// still the previous one.
	var outgoingSegment string
	if latest, lerr := s.dispatchRepo.LatestByRun(runID); lerr == nil && latest != nil {
		outgoingSegment = latest.ID.String()
	}
	resume := make([]string, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		switch {
		case blocked[row.TaskName]:
			// Snapshot the outgoing generation before the reset. Idempotent
			// per (task_run_id, segment): a closure that lists the same row
			// twice does not insert twice.
			if aerr := s.taskRepo.ArchiveAttempt(row, outgoingSegment, operator); aerr != nil {
				return fmt.Errorf("rerun: archive task %s: %w", row.TaskName, aerr)
			}
			row.Phase = runnerapi.TaskRunPending
			row.Message = "rerun requested by " + operator
			row.CompletionTime = nil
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
	// A rebuilt spec may name tasks the run has no row for (the pipeline
	// gained a task since the trigger). Seed them Pending so the segment
	// can execute them; tasks dropped from the spec simply keep their old
	// rows untouched and are never resumed.
	if refreshed != nil {
		have := make(map[string]bool, len(rows))
		for i := range rows {
			have[rows[i].TaskName] = true
		}
		for i := range apply.Spec.Tasks {
			t := &apply.Spec.Tasks[i]
			if have[t.Name] || !blocked[t.Name] {
				continue
			}
			if uerr := s.taskRepo.Upsert(&models.TaskRun{
				ID:            uuid.New(),
				PipelineRunID: runID,
				TaskName:      t.Name,
				StageName:     t.Stage,
				Type:          t.Type,
				Phase:         runnerapi.TaskRunPending,
				Message:       "rerun requested by " + operator,
			}); uerr != nil {
				return fmt.Errorf("rerun: seed task %s: %w", t.Name, uerr)
			}
		}
	}
	// The admission check above guarantees no active segment here; this is
	// a defensive sweep in case one appeared between the check and now.
	if active, lerr := s.dispatchRepo.ListActiveApplyByRun(runID); lerr == nil {
		for i := range active {
			_ = s.dispatchRepo.MarkDead(active[i].ID, "superseded by rerun of "+taskName)
		}
	}
	// enqueueSegment inspects run.Phase to decide whether to flip to
	// Running; hand it the post-CAS view.
	if eerr := s.enqueueSegment(run, apply, resume); eerr != nil {
		return eerr
	}
	// Re-pin the run to the config that is now driving it, and refresh the
	// denormalized params/version so the run detail reflects what executes.
	// Best-effort: the segment is already queued, a row update failure only
	// leaves the detail view stale.
	if refreshed != nil {
		if uerr := s.repo.Update(run); uerr != nil {
			applog.Warnf("run: re-pin config for run %s: %v", runID, uerr)
		}
	}
	return nil
}

// refreshedConfig carries the rebuilt inputs of a latest-config rerun.
type refreshedConfig struct {
	spec *runnerapi.PipelineRunSpec
}

// refreshRunConfig rebuilds the run's spec from the bound environment's
// current values overrides and the pipeline's present definition. It also
// mutates run (ConfigSnapshotID / Params / PipelineVersion) to the values
// that will drive the rerun; the caller persists the row after the segment
// is enqueued.
func (s *PipelineRunService) refreshRunConfig(run *models.PipelineRun) (*refreshedConfig, error) {
	badRequest := func(msg string) error {
		return common.DomainErrorWithReasons(common.KindRun, http.StatusBadRequest, 3,
			"Latest config unavailable", msg)
	}
	if s.configPinner == nil {
		return nil, badRequest("config pinning is not enabled on this hub")
	}
	if run.EnvironmentID == nil {
		return nil, badRequest("run is not bound to an environment; there is no environment config to refresh")
	}
	componentID := run.PipelineID
	if s.componentMeta != nil {
		cid, _, err := s.componentMeta.ResolveComponentOrg(run.PipelineID)
		if err != nil || cid == uuid.Nil {
			return nil, badRequest("cannot resolve the component owning this run")
		}
		componentID = cid
	}
	snapshotID, ok := s.configPinner.LatestConfig(componentID, *run.EnvironmentID)
	if !ok {
		return nil, badRequest("the bound environment has no saved config; save one before retrying with it")
	}
	p, err := s.pipelineRepo.GetByID(run.PipelineID)
	if err != nil {
		return nil, err
	}
	// The trigger-time run inputs stay in effect; only the environment tier
	// is re-read. spec.Params is rebuilt through the same four-tier chain.
	var req models.TriggerRequest
	if len(run.Params) > 0 {
		_ = json.Unmarshal(run.Params, &req.Params)
	}
	req.TargetNamespace = run.CRNamespace
	spec, err := s.buildSpec(run.PipelineID, &req, *run.EnvironmentID, &snapshotID)
	if err != nil {
		return nil, err
	}
	run.ConfigSnapshotID = &snapshotID
	run.PipelineVersion = p.Version
	if eff := s.triggerParams(p, *run.EnvironmentID, req.Params); len(eff) > 0 {
		if b, merr := json.Marshal(eff); merr == nil {
			run.Params = datatypes.JSON(b)
		}
	}
	return &refreshedConfig{spec: spec}, nil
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
	tr, err := s.taskRepo.GetByRunAndTaskName(runID, taskName)
	if err != nil {
		return nil, err
	}
	return s.taskRepo.ListAttempts(tr.ID)
}
