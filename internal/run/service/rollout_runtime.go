package service

// Hub-side rollout runtime glue (PLANS #41 S3, hub#119). The hub-side poller is
// started by the master replica's tick loop, NOT by the status callback: a
// Release task's deployment Job reports Succeeded through exec-callback, which
// only writes the task row. Every master tick then scans for Release tasks
// that are Succeeded with a RolloutSpec but have no live Controller, resolves
// the canary plan from the dispatch payload, and registers them. Because only
// the master ticks, the local entries map IS the cluster truth — no cross-
// replica lock is needed. All target I/O lives in internal/rollout; this file
// only bridges hub tables and callbacks.

import (
	"context"

	"github.com/google/uuid"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/rollout"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// SetRolloutDriver injects the coordinator. Nil disables hub-owned rollouts
// (legacy fixtures / non-exec mode).
//
// This is deliberately a setter rather than a PipelineRunOptions field: the
// coordinator is constructed with runSvc.FinishRolloutTask as a callback, so
// it cannot exist before the service does. The dependency is a genuine cycle
// (service → driver → service), which a constructor option cannot express.
func (s *PipelineRunService) SetRolloutDriver(d RolloutDriver) {
	s.rolloutDriver = d
}

// RolloutCandidate is one Release task the master should consider starting a
// Controller for. The service layer fills every field from hub-owned tables so
// the poller package needs no run-layer imports. Restore carries the
// persisted decision state when the task already has a non-terminal
// rollout_runs row (hub#120).
type RolloutCandidate struct {
	RunID         uuid.UUID
	TaskRunID     uuid.UUID
	EnvironmentID uuid.UUID
	Namespace     string
	Spec          runnerapi.RolloutSpec
	Restore       *rollout.Restore
}

// rolloutSnapshotSource is the optional persistence surface the master tick
// uses to decide what to do with a Succeeded Release task: which of them
// already finished (terminal row — skip, hub#122), and what decision state
// to restore for the in-flight ones (hub#120). Discovered by type assertion
// so test doubles that never exercise the rollout path keep compiling.
type rolloutSnapshotSource interface {
	ListSnapshotsByTaskRunIDs(taskRunIDs []uuid.UUID) ([]models.RolloutSnapshot, error)
}

type rolloutCandidateSource interface {
	// ListSucceededReleaseTasks returns Release-type task rows in phase
	// Succeeded, oldest first. The caller filters by spec / liveness.
	ListSucceededReleaseTasks() ([]models.TaskRun, error)
	// GetRolloutTask resolves a task row by primary key so the terminal
	// callback can find its owning run without any process-local index.
	GetRolloutTask(taskRunID uuid.UUID) (*models.TaskRun, error)
}

// ListRolloutCandidates implements the master tick's discovery step: every
// Succeeded Release task whose dispatch payload carries a RolloutSpec is a
// candidate. Liveness (already has a Controller) is the poller's concern.
func (s *PipelineRunService) ListRolloutCandidates(ctx context.Context) ([]RolloutCandidate, error) {
	if s.rolloutDriver == nil {
		return nil, nil
	}
	src, ok := s.taskRepo.(rolloutCandidateSource)
	if !ok {
		return nil, nil
	}
	rows, err := src.ListSucceededReleaseTasks()
	if err != nil {
		return nil, err
	}
	// One round trip decides both: a terminal rollout_runs row retires the
	// candidate (its Controller entry is gone, so re-listing it would restart
	// the rollout from step 0 — hub#122); a non-terminal row supplies the
	// decision state a new master restores from (hub#120).
	snapshots := map[uuid.UUID]models.RolloutSnapshot{}
	if snapSrc, ok := s.rolloutStore.(rolloutSnapshotSource); ok && len(rows) > 0 {
		ids := make([]uuid.UUID, 0, len(rows))
		for i := range rows {
			ids = append(ids, rows[i].ID)
		}
		snaps, serr := snapSrc.ListSnapshotsByTaskRunIDs(ids)
		if serr != nil {
			return nil, serr
		}
		for _, sn := range snaps {
			snapshots[sn.TaskRunID] = sn
		}
	}
	var out []RolloutCandidate
	for i := range rows {
		tr := &rows[i]
		if sn, has := snapshots[tr.ID]; has && runnerapi.IsRolloutTerminal(sn.Phase) {
			continue
		}
		run, err := s.repo.GetByID(tr.PipelineRunID)
		if err != nil || run == nil {
			continue
		}
		apply, aerr := s.latestApply(run.ID)
		if aerr != nil {
			applog.Warnf("run: rollout candidate task %s run %s: %v", tr.ID, run.ID, aerr)
			continue
		}
		var spec *runnerapi.RolloutSpec
		for j := range apply.Spec.Tasks {
			if apply.Spec.Tasks[j].Name == tr.TaskName {
				// The canary plan lives on the task's top-level RolloutSpec
				// (buildSpec fills it from the template's rolloutConfig).
				spec = apply.Spec.Tasks[j].RolloutSpec
				break
			}
		}
		if spec == nil {
			continue
		}
		cand := RolloutCandidate{
			RunID:         run.ID,
			TaskRunID:     tr.ID,
			EnvironmentID: run.EnvironmentID,
			Namespace:     run.CRNamespace,
			Spec:          *spec,
		}
		if sn, has := snapshots[tr.ID]; has {
			cand.Restore = &rollout.Restore{
				CurrentStepIndex:    sn.CurrentStepIndex,
				CurrentWeight:       sn.CurrentWeight,
				OperatorPaused:      sn.OperatorPaused,
				PauseStartTime:      sn.PauseStartTime,
				PauseStepIndex:      sn.PauseStepIndex,
				ConsecutiveFailures: sn.ConsecutiveFailures,
			}
		}
		out = append(out, cand)
	}
	return out, nil
}

// FinishRolloutTask is the coordinator's terminal callback. It writes the
// release task's phase and re-enters the orchestrator. Wired via a closure in
// cmd/hub so the coordinator need not know the service. The owning run is
// resolved from the task row itself — there is no process-local task→run
// index, so the callback works on whichever replica holds the Controller.
func (s *PipelineRunService) FinishRolloutTask(taskRunID uuid.UUID, phase runnerapi.RolloutPhase, message string) error {
	// Outcome mapping derives from runnerapi.RolloutSucceeded so the task row
	// and every other terminal-phase consumer agree on what "finished OK"
	// means (#83). A non-terminal phase here is a programming error upstream;
	// it still resolves to Succeeded so the orchestrator never wedges.
	var taskPhase runnerapi.TaskRunPhase
	if runnerapi.RolloutSucceeded(phase) {
		taskPhase = runnerapi.TaskRunSucceeded
	} else {
		taskPhase = runnerapi.TaskRunFailed
	}
	src, ok := s.taskRepo.(rolloutCandidateSource)
	if !ok {
		return nil
	}
	tr, err := src.GetRolloutTask(taskRunID)
	if err != nil || tr == nil {
		return err
	}
	tr.Phase = taskPhase
	tr.Message = message
	if err := s.taskRepo.Upsert(tr); err != nil {
		return err
	}
	return s.Advance(context.Background(), tr.PipelineRunID)
}

// StopRollouts stops all canary pollers of a run (cancel / rerun).
func (s *PipelineRunService) StopRollouts(runID uuid.UUID) {
	if s.rolloutDriver == nil {
		return
	}
	s.rolloutDriver.StopRunRollouts(runID)
}

// rolloutRuntimeState holds the per-run bookkeeping used by the glue. It is
// embedded in PipelineRunService alongside the existing fields.
type rolloutRuntimeState struct {
	rolloutDriver RolloutDriver
}
