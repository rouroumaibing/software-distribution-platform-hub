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
// the poller package needs no run-layer imports.
type RolloutCandidate struct {
	RunID         uuid.UUID
	TaskRunID     uuid.UUID
	EnvironmentID uuid.UUID
	Namespace     string
	Spec          runnerapi.RolloutSpec
}

// rolloutCandidateSource is the optional persistence surface the master tick
// uses to discover Succeeded Release tasks. Discovered by type assertion so
// test doubles that never exercise the rollout path keep compiling.
// rolloutTerminalSnapshotStore is the optional half of RolloutSnapshotStore
// the discovery step needs: which of these tasks already finished a rollout.
// Discovered by type assertion so the five test fakes that implement only
// UpsertSnapshot keep compiling.
type rolloutTerminalSnapshotStore interface {
	ListTerminalTaskRunIDs(taskRunIDs []uuid.UUID) ([]uuid.UUID, error)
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
	// Retire candidates whose rollout already reached a terminal phase. A
	// finished Controller's entry is removed from the poller, so without this
	// the next tick would re-register the still-Succeeded task and restart
	// the rollout from step 0 (hub#122).
	finished := map[uuid.UUID]struct{}{}
	if termSrc, ok := s.rolloutStore.(rolloutTerminalSnapshotStore); ok && len(rows) > 0 {
		ids := make([]uuid.UUID, 0, len(rows))
		for i := range rows {
			ids = append(ids, rows[i].ID)
		}
		done, derr := termSrc.ListTerminalTaskRunIDs(ids)
		if derr != nil {
			return nil, derr
		}
		for _, id := range done {
			finished[id] = struct{}{}
		}
	}
	var out []RolloutCandidate
	for i := range rows {
		tr := &rows[i]
		if _, skip := finished[tr.ID]; skip {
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
		out = append(out, RolloutCandidate{
			RunID:         run.ID,
			TaskRunID:     tr.ID,
			EnvironmentID: run.EnvironmentID,
			Namespace:     run.CRNamespace,
			Spec:          *spec,
		})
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
