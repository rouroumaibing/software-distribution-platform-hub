package service

// Hub-side rollout runtime glue (PLANS #41 S3). The run service starts a
// progressive-delivery poller when a Release task's deployment Job reports
// Succeeded (the user's helm/kubectl Job has deployed stable+canary workloads),
// maps the terminal rollout back onto the task phase, and re-enters the
// orchestrator so downstream tasks advance. All target I/O lives in
// internal/rollout; this file only bridges hub tables and callbacks.

import (
	"context"
	"sync"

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

// maybeStartRollout starts the canary poller once, when a Release task with
// a Canary spec first reports Succeeded. Called from ApplyStatus after the
// task status write. No-op unless a driver is wired.
func (s *PipelineRunService) maybeStartRollout(ctx context.Context, run *models.PipelineRun, taskName string, phase runnerapi.TaskRunPhase) {
	if s.rolloutDriver == nil || phase != runnerapi.TaskRunSucceeded {
		return
	}
	tr, err := s.taskRepo.GetByRunAndTaskName(run.ID, taskName)
	if err != nil || tr == nil || tr.Type != runnerapi.TaskTypeRelease {
		return
	}
	s.rolloutStartedMu.Lock()
	if _, ok := s.rolloutStarted[tr.ID]; ok {
		s.rolloutStartedMu.Unlock()
		return
	}
	s.rolloutStarted[tr.ID] = run.ID
	s.rolloutStartedMu.Unlock()

	apply, aerr := s.latestApply(run.ID)
	if aerr != nil {
		s.unmarkRolloutStarted(tr.ID)
		return
	}
	var spec *runnerapi.RolloutSpec
	for i := range apply.Spec.Tasks {
		t := &apply.Spec.Tasks[i]
		if t.Name == taskName {
			// The canary plan lives on the task's top-level RolloutSpec
			// (buildSpec fills it from the template's rolloutConfig, and
			// jobbuild keys the Release+Canary branch off the same field).
			// ReleaseSpec.Canary was a duplicate with no writer anywhere.
			spec = t.RolloutSpec
			break
		}
	}
	if spec == nil {
		s.unmarkRolloutStarted(tr.ID)
		return
	}
	if err := s.rolloutDriver.StartRollout(run.ID, tr.ID, run.EnvironmentID, run.CRNamespace, *spec); err != nil {
		s.unmarkRolloutStarted(tr.ID)
		applog.Warnf("run: start rollout poller for task %q run %s failed: %v", taskName, run.ID, err)
		return
	}
	applog.Infof("run: rollout poller started for task %q run %s workload %s", taskName, run.ID, spec.WorkloadRef)
}

func (s *PipelineRunService) unmarkRolloutStarted(taskRunID uuid.UUID) {
	s.rolloutStartedMu.Lock()
	delete(s.rolloutStarted, taskRunID)
	s.rolloutStartedMu.Unlock()
}

// FinishRolloutTask is the coordinator's terminal callback. It writes the
// release task's phase and re-enters the orchestrator. Wired via a closure in
// cmd/hub so the coordinator need not know the service.
func (s *PipelineRunService) FinishRolloutTask(taskRunID uuid.UUID, phase runnerapi.RolloutPhase, message string) error {
	s.rolloutStartedMu.Lock()
	runID, tracked := s.rolloutStarted[taskRunID]
	delete(s.rolloutStarted, taskRunID)
	s.rolloutStartedMu.Unlock()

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
	// Resolve the task row via the tracked run (rerun may have new rows, so
	// match by the polled taskRunID through a full scan of the run's tasks).
	if tracked {
		rows, err := s.taskRepo.ListByPipelineRunID(runID)
		if err == nil {
			for i := range rows {
				if rows[i].ID == taskRunID {
					rows[i].Phase = taskPhase
					rows[i].Message = message
					if uerr := s.taskRepo.Upsert(&rows[i]); uerr != nil {
						return uerr
					}
					break
				}
			}
		}
		return s.Advance(context.Background(), runID)
	}
	return nil
}

// StopRollouts stops all canary pollers of a run (cancel / rerun).
func (s *PipelineRunService) StopRollouts(runID uuid.UUID) {
	if s.rolloutDriver == nil {
		return
	}
	s.rolloutDriver.StopRunRollouts(runID)
	s.rolloutStartedMu.Lock()
	for tid, rid := range s.rolloutStarted {
		if rid == runID {
			delete(s.rolloutStarted, tid)
		}
	}
	s.rolloutStartedMu.Unlock()
}

// rolloutRuntimeState holds the per-run bookkeeping used by the glue. It is
// embedded in PipelineRunService alongside the existing fields.
type rolloutRuntimeState struct {
	rolloutDriver    RolloutDriver
	rolloutStarted   map[uuid.UUID]uuid.UUID // taskRunID → runID
	rolloutStartedMu sync.Mutex
}
