package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// recordingDriver is a RolloutDriver double; discovery tests only need the
// driver to be non-nil so the service takes the rollout path.
type recordingDriver struct{}

func (d *recordingDriver) StartRollout(runID, _, _ uuid.UUID, _ string, spec runnerapi.RolloutSpec) error {
	return nil
}
func (d *recordingDriver) ControlRollout(uuid.UUID, runnerapi.RolloutAction) error { return nil }
func (d *recordingDriver) StopRunRollouts(uuid.UUID)                               {}

// rolloutCandidateFixture wires a run service whose task rows and dispatch
// payload are the only inputs the master discovery tick needs (hub#119).
type rolloutCandidateFixture struct {
	svc   *PipelineRunService
	runID uuid.UUID
}

func newRolloutCandidateFixture(t *testing.T, run *models.PipelineRun, tasks []models.TaskRun, spec *runnerapi.RolloutSpec, taskName string) *rolloutCandidateFixture {
	t.Helper()
	f := &rolloutCandidateFixture{runID: run.ID}
	taskStore := &statefulTaskStore{rows: tasks}
	dispatch := newFakeDispatchStore()
	if spec != nil {
		ts := runnerapi.PipelineTaskSpec{Name: taskName, Type: runnerapi.TaskTypeRelease, RolloutSpec: spec}
		payload, err := json.Marshal(&runnerapi.ApplyPipelineRunPayload{Spec: runnerapi.PipelineRunSpec{Tasks: []runnerapi.PipelineTaskSpec{ts}}})
		require.NoError(t, err)
		require.NoError(t, dispatch.Create(&models.DispatchJob{ID: uuid.New(), PipelineRunID: run.ID, Kind: "apply", Payload: payload}))
	}
	runs := newFakePipelineRunStore()
	require.NoError(t, runs.Create(run))
	f.svc = &PipelineRunService{
		repo:         runs,
		taskRepo:     taskStore,
		dispatchRepo: dispatch,
		rolloutRuntimeState: rolloutRuntimeState{
			rolloutDriver: &recordingDriver{},
		},
	}
	return f
}

// A Succeeded Release task carrying a RolloutSpec is a candidate; the master
// discovery tick must resolve its run, environment, namespace and spec from
// hub-owned tables alone (no callback, no process-local index).
func TestListRolloutCandidates_ResolvesFromTables(t *testing.T) {
	runID, envID, taskID := uuid.New(), uuid.New(), uuid.New()
	spec := &runnerapi.RolloutSpec{WorkloadRef: "web", Steps: []runnerapi.CanaryStep{{SetWeight: int32Ptr(20)}}}
	run := &models.PipelineRun{ID: runID, EnvironmentID: envID, CRNamespace: "canary-ns"}
	tasks := []models.TaskRun{{
		ID: taskID, PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}
	f := newRolloutCandidateFixture(t, run, tasks, spec, "canary-deploy")

	cands, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	require.Len(t, cands, 1)
	require.Equal(t, runID, cands[0].RunID)
	require.Equal(t, taskID, cands[0].TaskRunID)
	require.Equal(t, envID, cands[0].EnvironmentID)
	require.Equal(t, "canary-ns", cands[0].Namespace)
	require.Equal(t, "web", cands[0].Spec.WorkloadRef)
}

// Candidates are idempotent: calling discovery twice yields the same single
// candidate, and the poller's "already has an entry" check is what prevents
// a second Controller — not anything in the service layer.
func TestListRolloutCandidates_Idempotent(t *testing.T) {
	runID, taskID := uuid.New(), uuid.New()
	spec := &runnerapi.RolloutSpec{WorkloadRef: "web"}
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New()}
	f := newRolloutCandidateFixture(t, run, []models.TaskRun{{
		ID: taskID, PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}, spec, "canary-deploy")

	first, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	second, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Len(t, second, 1)
	require.Equal(t, first[0].TaskRunID, second[0].TaskRunID)
}

// A Release task without a rollout spec is a plain apply and never a
// candidate, even though it is Succeeded.
func TestListRolloutCandidates_NoSpecNoCandidate(t *testing.T) {
	runID := uuid.New()
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New()}
	f := newRolloutCandidateFixture(t, run, []models.TaskRun{{
		ID: uuid.New(), PipelineRunID: runID, TaskName: "apply",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}, nil, "apply")

	cands, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	require.Empty(t, cands)
}

// A non-Succeeded Release task (still Running) is not a candidate: the Job
// has not finished deploying stable+canary yet.
func TestListRolloutCandidates_RunningTaskExcluded(t *testing.T) {
	runID := uuid.New()
	spec := &runnerapi.RolloutSpec{WorkloadRef: "web"}
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New()}
	f := newRolloutCandidateFixture(t, run, []models.TaskRun{{
		ID: uuid.New(), PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunRunning,
	}}, spec, "canary-deploy")

	cands, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	require.Empty(t, cands)
}

// With no driver wired (legacy / non-exec mode) discovery is a no-op.
func TestListRolloutCandidates_NoDriverNoop(t *testing.T) {
	runID := uuid.New()
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New()}
	f := newRolloutCandidateFixture(t, run, nil, nil, "x")
	f.svc.rolloutDriver = nil

	cands, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	require.Nil(t, cands)
}

// FinishRolloutTask must find the owning run from the task row alone (there
// is no process-local task→run index any more) and re-enter the orchestrator.
func TestFinishRolloutTask_ResolvesRunFromTaskRow(t *testing.T) {
	runID, taskID := uuid.New(), uuid.New()
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New(), Phase: runnerapi.PipelineRunRunning}
	// Advance re-enters the orchestrator, which reads the apply payload; give
	// it one so the terminal callback can complete end to end.
	f := newRolloutCandidateFixture(t, run, []models.TaskRun{{
		ID: taskID, PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}, &runnerapi.RolloutSpec{WorkloadRef: "web"}, "canary-deploy")

	require.NoError(t, f.svc.FinishRolloutTask(taskID, runnerapi.RolloutDegraded, "unhealthy at 40%"))
	row, err := f.svc.taskRepo.(*statefulTaskStore).GetRolloutTask(taskID)
	require.NoError(t, err)
	require.Equal(t, runnerapi.TaskRunFailed, row.Phase, "a degraded rollout fails the release task")
	require.Equal(t, "unhealthy at 40%", row.Message)
}

func int32Ptr(v int32) *int32 { return &v }

// hub#119/hub#120c: a standby with no forwarder wired must refuse rollout
// control with a coded 409 that names the master, never a bare 500 — the
// fallback for in-cluster clients that can address a PodIP. A master (gate
// open) routes straight to the driver.
func TestControlRollout_StandbyRefusesWithMasterHint(t *testing.T) {
	runID, taskID := uuid.New(), uuid.New()
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New()}
	f := newRolloutCandidateFixture(t, run, []models.TaskRun{{
		ID: taskID, PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}, nil, "canary-deploy")

	standby := false
	f.svc.sweepGate = func() bool { return !standby }
	f.svc.masterHint = func() string { return "10.0.0.7" }

	require.NoError(t, f.svc.ControlRollout(context.Background(), runID, "canary-deploy", runnerapi.RolloutActionPause, "alice"),
		"master must route control to the driver")

	standby = true
	err := f.svc.ControlRollout(context.Background(), runID, "canary-deploy", runnerapi.RolloutActionPause, "alice")
	require.Error(t, err)
	ae, ok := err.(*common.APIError)
	require.True(t, ok, "standby refusal must be a coded APIError, got %T", err)
	require.Equal(t, http.StatusConflict, ae.Code)
	require.Contains(t, ae.Reasons, "master=10.0.0.7")
}

// snapshotSourceStore implements the optional ListSnapshotsByTaskRunIDs the
// discovery step consults: terminal rows retire a candidate (hub#122),
// non-terminal rows supply restore state (hub#120).
type snapshotSourceStore struct {
	rows map[uuid.UUID]models.RolloutSnapshot
}

func (s *snapshotSourceStore) UpsertSnapshot(uuid.UUID, runnerapi.RolloutStatusSummary, time.Time) error {
	return nil
}

func (s *snapshotSourceStore) ListSnapshotsByTaskRunIDs(ids []uuid.UUID) ([]models.RolloutSnapshot, error) {
	var out []models.RolloutSnapshot
	for _, id := range ids {
		if r, ok := s.rows[id]; ok {
			out = append(out, r)
		}
	}
	return out, nil
}

// A task whose rollout already reached a terminal phase must NOT come back as
// a discovery candidate: its Controller entry is retired on completion, so
// re-listing it would restart a finished rollout from step 0 on the next tick
// (hub#122).
func TestListRolloutCandidates_TerminalSnapshotExcluded(t *testing.T) {
	spec := &runnerapi.RolloutSpec{WorkloadRef: "app", Steps: []runnerapi.CanaryStep{{SetWeight: int32Ptr(20)}}}
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRNamespace: "ns", Phase: "Succeeded"}
	tasks := []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: run.ID, TaskName: "canary", Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded},
	}
	f := newRolloutCandidateFixture(t, run, tasks, spec, "canary")
	f.svc.rolloutStore = &snapshotSourceStore{rows: map[uuid.UUID]models.RolloutSnapshot{
		tasks[0].ID: {TaskRunID: tasks[0].ID, Phase: runnerapi.RolloutHealthy},
	}}

	cands, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	require.Empty(t, cands, "a task with a terminal rollout snapshot must not be re-discovered")
}

// A non-terminal snapshot (e.g. Paused by operator) must stay a candidate so
// a new master can take the in-flight rollout over after a restart — and it
// must carry the persisted decision state so the hold survives the handover
// (hub#120).
func TestListRolloutCandidates_NonTerminalSnapshotRestoresState(t *testing.T) {
	spec := &runnerapi.RolloutSpec{WorkloadRef: "app", Steps: []runnerapi.CanaryStep{{SetWeight: int32Ptr(20)}}}
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRNamespace: "ns", Phase: "Succeeded"}
	tasks := []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: run.ID, TaskName: "canary", Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded},
	}
	pauseAt := time.Now().Add(-30 * time.Second)
	f := newRolloutCandidateFixture(t, run, tasks, spec, "canary")
	f.svc.rolloutStore = &snapshotSourceStore{rows: map[uuid.UUID]models.RolloutSnapshot{
		tasks[0].ID: {
			TaskRunID: tasks[0].ID, Phase: runnerapi.RolloutPaused,
			CurrentStepIndex: 1, CurrentWeight: 20, OperatorPaused: true,
			PauseStartTime: &pauseAt, PauseStepIndex: 1, ConsecutiveFailures: 2,
		},
	}}

	cands, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	require.Len(t, cands, 1)
	require.NotNil(t, cands[0].Restore, "a non-terminal snapshot must produce restore state")
	require.True(t, cands[0].Restore.OperatorPaused, "operator hold must survive the handover")
	require.Equal(t, int32(1), cands[0].Restore.CurrentStepIndex)
	require.Equal(t, int32(20), cands[0].Restore.CurrentWeight)
	require.Equal(t, int32(2), cands[0].Restore.ConsecutiveFailures)
	require.NotNil(t, cands[0].Restore.PauseStartTime, "pause clock must survive the handover")
}

// A task with no rollout_runs row at all is a fresh rollout: candidate with
// nil Restore.
func TestListRolloutCandidates_NoSnapshotIsFresh(t *testing.T) {
	spec := &runnerapi.RolloutSpec{WorkloadRef: "app", Steps: []runnerapi.CanaryStep{{SetWeight: int32Ptr(20)}}}
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRNamespace: "ns", Phase: "Succeeded"}
	tasks := []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: run.ID, TaskName: "canary", Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded},
	}
	f := newRolloutCandidateFixture(t, run, tasks, spec, "canary")
	f.svc.rolloutStore = &snapshotSourceStore{}

	cands, err := f.svc.ListRolloutCandidates(context.Background())
	require.NoError(t, err)
	require.Len(t, cands, 1)
	require.Nil(t, cands[0].Restore, "a task without a snapshot row is a fresh rollout")
}

// recordingForwarder captures what a standby relays to the master.
type recordingForwarder struct {
	calls []struct {
		master   string
		runID    uuid.UUID
		taskName string
		action   runnerapi.RolloutAction
		operator string
	}
	err error
}

func (f *recordingForwarder) ForwardRolloutControl(_ context.Context, master string, runID uuid.UUID, taskName string, action runnerapi.RolloutAction, operator string) error {
	f.calls = append(f.calls, struct {
		master   string
		runID    uuid.UUID
		taskName string
		action   runnerapi.RolloutAction
		operator string
	}{master, runID, taskName, action, operator})
	return f.err
}

// hub#120c: a standby with a forwarder wired relays the command to the
// master instead of answering 409 — the browser cannot address the master's
// PodIP, so the hint alone was unactionable.
func TestControlRollout_StandbyForwardsToMaster(t *testing.T) {
	runID, taskID := uuid.New(), uuid.New()
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New()}
	f := newRolloutCandidateFixture(t, run, []models.TaskRun{{
		ID: taskID, PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}, nil, "canary-deploy")
	f.svc.sweepGate = func() bool { return false } // standby
	f.svc.masterHint = func() string { return "10.0.0.7" }
	fwd := &recordingForwarder{}
	f.svc.SetRolloutForwarder(fwd)

	require.NoError(t, f.svc.ControlRollout(context.Background(), runID, "canary-deploy", runnerapi.RolloutActionPromote, "alice"))
	require.Len(t, fwd.calls, 1, "standby must forward exactly once")
	require.Equal(t, "10.0.0.7", fwd.calls[0].master)
	require.Equal(t, runID, fwd.calls[0].runID)
	require.Equal(t, "canary-deploy", fwd.calls[0].taskName)
	require.Equal(t, runnerapi.RolloutActionPromote, fwd.calls[0].action)
	require.Equal(t, "alice", fwd.calls[0].operator)
}

// hub#120c: when the master is unknown (hint empty / "unknown") or no
// forwarder is wired, the standby keeps the 409 + hint fallback so an
// in-cluster client can still follow it.
func TestControlRollout_StandbyFallsBackTo409WithoutForwardableMaster(t *testing.T) {
	runID, taskID := uuid.New(), uuid.New()
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New()}
	f := newRolloutCandidateFixture(t, run, []models.TaskRun{{
		ID: taskID, PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}, nil, "canary-deploy")
	f.svc.sweepGate = func() bool { return false }
	f.svc.SetRolloutForwarder(&recordingForwarder{})

	f.svc.masterHint = func() string { return "" }
	err := f.svc.ControlRollout(context.Background(), runID, "canary-deploy", runnerapi.RolloutActionPause, "alice")
	require.Error(t, err)
	ae, ok := err.(*common.APIError)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, ae.Code)
	require.Contains(t, ae.Reasons, "master=unknown")

	f.svc.masterHint = func() string { return "unknown" }
	err = f.svc.ControlRollout(context.Background(), runID, "canary-deploy", runnerapi.RolloutActionPause, "alice")
	require.Error(t, err)
	ae, ok = err.(*common.APIError)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, ae.Code)
}

// hub#120c: a forwarding failure surfaces as an error, never as a silent
// success — the operator must not believe a command was applied when the
// master never received it.
func TestControlRollout_ForwardFailureIsAnError(t *testing.T) {
	runID, taskID := uuid.New(), uuid.New()
	run := &models.PipelineRun{ID: runID, EnvironmentID: uuid.New()}
	f := newRolloutCandidateFixture(t, run, []models.TaskRun{{
		ID: taskID, PipelineRunID: runID, TaskName: "canary-deploy",
		Type: runnerapi.TaskTypeRelease, Phase: runnerapi.TaskRunSucceeded,
	}}, nil, "canary-deploy")
	f.svc.sweepGate = func() bool { return false }
	f.svc.masterHint = func() string { return "10.0.0.7" }
	f.svc.SetRolloutForwarder(&recordingForwarder{err: errors.New("dial tcp: connection refused")})

	err := f.svc.ControlRollout(context.Background(), runID, "canary-deploy", runnerapi.RolloutActionPause, "alice")
	require.Error(t, err)
	require.Contains(t, err.Error(), "via master 10.0.0.7")
	require.Contains(t, err.Error(), "connection refused")
}
