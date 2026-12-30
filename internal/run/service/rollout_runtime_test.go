package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// recordingDriver captures StartRollout so the test can assert that the
// poller is handed the task's rollout spec. It implements RolloutDriver.
type recordingDriver struct {
	started []runnerapi.RolloutSpec
	runs    []uuid.UUID
}

func (d *recordingDriver) StartRollout(runID, _, _ uuid.UUID, _ string, spec runnerapi.RolloutSpec) error {
	d.started = append(d.started, spec)
	d.runs = append(d.runs, runID)
	return nil
}
func (d *recordingDriver) ControlRollout(uuid.UUID, runnerapi.RolloutAction) error { return nil }
func (d *recordingDriver) StopRunRollouts(uuid.UUID)                               {}

// A Release task with a canary spec carries it on the task's top-level
// RolloutSpec (populated by buildSpec from the template's rolloutConfig).
// maybeStartRollout must read that field: the former ReleaseSpec.Canary
// read was a dead field with no writer anywhere in the repo, so the
// poller never started for a real canary task.
func TestMaybeStartRollout_ReadsTaskRolloutSpec(t *testing.T) {
	runID := uuid.New()
	envID := uuid.New()
	taskRunID := uuid.New()
	spec := runnerapi.RolloutSpec{WorkloadRef: "web", Steps: []runnerapi.CanaryStep{{SetWeight: int32Ptr(20)}}}

	tasks := &statefulTaskStore{rows: []models.TaskRun{{
		ID: taskRunID, PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}}
	payload, err := json.Marshal(&runnerapi.ApplyPipelineRunPayload{Spec: runnerapi.PipelineRunSpec{
		Tasks: []runnerapi.PipelineTaskSpec{{
			Name: "canary-deploy", Type: runnerapi.TaskTypeRelease,
			RolloutSpec: &spec,
			ReleaseSpec: &runnerapi.ReleaseSpec{Source: runnerapi.ReleaseSourceManifest},
		}},
	}})
	require.NoError(t, err)
	dispatch := newFakeDispatchStore()
	require.NoError(t, dispatch.Create(&models.DispatchJob{ID: uuid.New(), PipelineRunID: runID, Kind: "apply", Payload: payload}))

	drv := &recordingDriver{}
	svc := &PipelineRunService{
		taskRepo:     tasks,
		dispatchRepo: dispatch,
		rolloutRuntimeState: rolloutRuntimeState{
			rolloutDriver:  drv,
			rolloutStarted: map[uuid.UUID]uuid.UUID{},
		},
	}

	run := &models.PipelineRun{ID: runID, EnvironmentID: envID, CRNamespace: "default"}
	svc.maybeStartRollout(context.Background(), run, "canary-deploy", runnerapi.TaskRunSucceeded)

	require.Len(t, drv.started, 1, "poller must start once for a Succeeded Release task carrying a RolloutSpec")
	require.Equal(t, "web", drv.started[0].WorkloadRef)
	require.Equal(t, []uuid.UUID{runID}, drv.runs)

	// Second status frame for the same task must not start a second poller.
	svc.maybeStartRollout(context.Background(), run, "canary-deploy", runnerapi.TaskRunSucceeded)
	require.Len(t, drv.started, 1, "poller must start only once per task")
}

// A Release task without a rollout spec is a plain apply: no poller.
func TestMaybeStartRollout_NoSpecNoPoller(t *testing.T) {
	runID := uuid.New()
	taskRunID := uuid.New()
	tasks := &statefulTaskStore{rows: []models.TaskRun{{
		ID: taskRunID, PipelineRunID: runID, TaskName: "apply",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}}
	payload, err := json.Marshal(&runnerapi.ApplyPipelineRunPayload{Spec: runnerapi.PipelineRunSpec{
		Tasks: []runnerapi.PipelineTaskSpec{{
			Name: "apply", Type: runnerapi.TaskTypeRelease,
			ReleaseSpec: &runnerapi.ReleaseSpec{Source: runnerapi.ReleaseSourceManifest},
		}},
	}})
	require.NoError(t, err)
	dispatch := newFakeDispatchStore()
	require.NoError(t, dispatch.Create(&models.DispatchJob{ID: uuid.New(), PipelineRunID: runID, Kind: "apply", Payload: payload}))

	drv := &recordingDriver{}
	svc := &PipelineRunService{
		taskRepo:     tasks,
		dispatchRepo: dispatch,
		rolloutRuntimeState: rolloutRuntimeState{
			rolloutDriver:  drv,
			rolloutStarted: map[uuid.UUID]uuid.UUID{},
		},
	}
	svc.maybeStartRollout(context.Background(), &models.PipelineRun{ID: runID}, "apply", runnerapi.TaskRunSucceeded)
	require.Empty(t, drv.started)
}

func int32Ptr(v int32) *int32 { return &v }
