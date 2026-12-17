package service

// Orchestrator runtime: bridges the pure Decide() state machine to the hub's
// durable dispatch queue. It owns the "one active segment per run" invariant
// and the actions that Decide() deliberately cannot perform (DB writes,
// enqueue, phase transitions). No topology sorting happens here — the spec
// order from the trigger is the only order (PLANS #41 / ruling 1).

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
)

// Advance is the sink the exec callback calls after a segment-done frame.
// Legacy WS runs (execEnabled=false) are untouched.
func (s *PipelineRunService) Advance(ctx context.Context, runID uuid.UUID) error {
	return s.advance(ctx, runID)
}

func (s *PipelineRunService) advance(ctx context.Context, runID uuid.UUID) error {
	if !s.execEnabled {
		return nil
	}
	s.advanceMu.Lock()
	defer s.advanceMu.Unlock()

	// One active segment per run. Completed/dead rows no longer block the
	// next segment; the segment-done callback marks the finished row completed.
	active, err := s.dispatchRepo.ListActiveApplyByRun(runID)
	if err != nil {
		return fmt.Errorf("orchestrator: active segment lookup: %w", err)
	}
	if len(active) > 0 {
		return nil
	}

	run, err := s.repo.GetByID(runID)
	if err != nil {
		return fmt.Errorf("orchestrator: run lookup: %w", err)
	}
	if isTerminalPhase(run.Phase) {
		return nil
	}

	apply, err := s.latestApply(runID)
	if err != nil {
		return err
	}
	states, err := s.taskStates(runID, &apply.Spec)
	if err != nil {
		return err
	}

	decision := Decide(&apply.Spec, states)
	switch decision.Action {
	case ActionLaunch, ActionRetry:
		if err := s.enqueueSegment(run, apply, decision.ResumeFrom); err != nil {
			return err
		}
		applog.Infof("run: orchestrator %s for run %s (%s), resume=%d", decision.Action, runID, decision.Reason, len(decision.ResumeFrom))
	case ActionApproved:
		// Approval nodes run no Job: mark the hub task row Succeeded directly,
		// then re-decide so downstream work launches in the same callback.
		tr, gerr := s.taskRepo.GetByRunAndTaskName(runID, decision.TaskName)
		if gerr == nil && tr != nil && tr.Phase != runnerapi.TaskRunSucceeded {
			tr.Phase = runnerapi.TaskRunSucceeded
			if uerr := s.taskRepo.Upsert(tr); uerr != nil {
				return fmt.Errorf("orchestrator: mark approval succeeded: %w", uerr)
			}
		}
		return s.advance(ctx, runID)
	case ActionWaitApproval:
		if run.Phase != runnerapi.PipelineRunWaitingApproval {
			return s.setRunPhase(run, runnerapi.PipelineRunWaitingApproval, "waiting for approval gate")
		}
	case ActionReject:
		return s.setRunPhase(run, runnerapi.PipelineRunFailed, "approval rejected: "+decision.TaskName)
	case ActionFail:
		return s.setRunPhase(run, runnerapi.PipelineRunFailed, decision.Reason)
	case ActionSucceed:
		return s.setRunPhase(run, runnerapi.PipelineRunSucceeded, "all tasks succeeded")
	case ActionWaitInflight:
		// No-op: the running segment's segment-done frame will re-enter.
	}
	return nil
}

// latestApply decodes the newest apply payload. Every segment copies the
// trigger-time spec verbatim, so any apply row is a valid state-machine input.
func (s *PipelineRunService) latestApply(runID uuid.UUID) (*runnerapi.ApplyPipelineRunPayload, error) {
	job, err := s.dispatchRepo.LatestByRun(runID)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: latest apply job: %w", err)
	}
	apply := &runnerapi.ApplyPipelineRunPayload{}
	if err := json.Unmarshal(job.Payload, apply); err != nil {
		return nil, fmt.Errorf("orchestrator: decode apply payload: %w", err)
	}
	if len(apply.Spec.Tasks) == 0 {
		return nil, fmt.Errorf("orchestrator: apply payload has no tasks (run %s)", runID)
	}
	return apply, nil
}

// taskStates builds the orchestrator read model from hub-owned tables only.
func (s *PipelineRunService) taskStates(runID uuid.UUID, spec *runnerapi.PipelineRunSpec) ([]TaskState, error) {
	rows, err := s.taskRepo.ListByPipelineRunID(runID)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: list task runs: %w", err)
	}
	byName := map[string]*models.TaskRun{}
	for i := range rows {
		byName[rows[i].TaskName] = &rows[i]
	}
	var approvals []*models.PipelineApproval
	if s.approvalRepo != nil {
		all, aerr := s.approvalRepo.ListByRun(runID)
		if aerr != nil {
			return nil, fmt.Errorf("orchestrator: list approvals: %w", aerr)
		}
		for i := range all {
			approvals = append(approvals, &all[i])
		}
	}
	approvalByTaskID := map[uuid.UUID]*models.PipelineApproval{}
	for _, pa := range approvals {
		if pa.TaskRunID != nil {
			approvalByTaskID[*pa.TaskRunID] = pa
		}
	}

	states := make([]TaskState, 0, len(spec.Tasks))
	for _, t := range spec.Tasks {
		state := TaskState{Name: t.Name, Type: t.Type, DependsOn: t.DependsOn}
		if row := byName[t.Name]; row != nil {
			state.Phase = row.Phase
			state.RetryCount = row.RetryCount
			if pa := approvalByTaskID[row.ID]; pa != nil && pa.Status != "Pending" {
				state.ApprovalDecided = true
				state.Approved = pa.Status == "Approved"
			}
		}
		if t.RetryPolicy != nil {
			state.MaxRetries = t.RetryPolicy.MaxRetries
		}
		states = append(states, state)
	}
	return states, nil
}

// enqueueSegment persists one resume Job carrying the same trigger-time spec
// plus the hub-completed task set. The runner never recomputes order.
func (s *PipelineRunService) enqueueSegment(run *models.PipelineRun, apply *runnerapi.ApplyPipelineRunPayload, resumeFrom []string) error {
	next := *apply
	next.ResumeFrom = append([]string(nil), resumeFrom...)
	if err := s.enqueueDispatch(run.ID, run.TargetID, &next); err != nil {
		return fmt.Errorf("orchestrator: enqueue resume segment for run %s: %w", run.ID, err)
	}
	if run.Phase != runnerapi.PipelineRunRunning {
		return s.setRunPhase(run, runnerapi.PipelineRunRunning, "orchestrator launched next segment")
	}
	return nil
}

// setRunPhase writes a phase transition only when the run is still active.
// Terminal phases stay absorbing; a lost race is logged and accepted (the
// winning writer already moved the run).
func (s *PipelineRunService) setRunPhase(run *models.PipelineRun, phase runnerapi.PipelineRunPhase, message string) error {
	if isTerminalPhase(run.Phase) {
		return nil
	}
	from := []string{
		string(runnerapi.PipelineRunPending),
		string(runnerapi.PipelineRunPendingQueue),
		string(runnerapi.PipelineRunRunning),
		string(runnerapi.PipelineRunWaitingApproval),
	}
	if cas, ok := s.repo.(phaseCASStore); ok {
		var completion *time.Time
		if isTerminalPhase(phase) {
			now := time.Now()
			completion = &now
		}
		n, err := cas.TransitionPhase(run.ID, from, phase, message, completion)
		if err != nil {
			return fmt.Errorf("orchestrator: phase transition: %w", err)
		}
		if n == 0 {
			applog.Infof("run: orchestrator phase transition lost for run %s (want %s)", run.ID, phase)
		}
		return nil
	}
	run.Phase = phase
	run.Message = message
	if isTerminalPhase(phase) {
		now := time.Now()
		run.CompletionTime = &now
	}
	return s.repo.Update(run)
}
