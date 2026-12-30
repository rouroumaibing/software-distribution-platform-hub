package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

type statefulTaskStore struct{ rows []models.TaskRun }

func (s statefulTaskStore) ListAttempts(uuid.UUID) ([]models.TaskRunAttempt, error) { return nil, nil }
func (s statefulTaskStore) ArchiveAttempt(*models.TaskRun, string, string) error    { return nil }

func (s *statefulTaskStore) Upsert(t *models.TaskRun) error {
	for i := range s.rows {
		if s.rows[i].ID == t.ID {
			s.rows[i] = *t
			return nil
		}
	}
	s.rows = append(s.rows, *t)
	return nil
}
func (s *statefulTaskStore) SaveStatus(uuid.UUID, runnerapi.TaskRunStatusSummary) error { return nil }
func (s *statefulTaskStore) GetByRunAndTaskName(_ uuid.UUID, name string) (*models.TaskRun, error) {
	for i := range s.rows {
		if s.rows[i].TaskName == name {
			return &s.rows[i], nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}
func (s *statefulTaskStore) ListByPipelineRunID(uuid.UUID) ([]models.TaskRun, error) {
	return append([]models.TaskRun(nil), s.rows...), nil
}

// rolloutCandidateSource double for the master discovery tick (hub#119).
func (s *statefulTaskStore) ListSucceededReleaseTasks() ([]models.TaskRun, error) {
	var out []models.TaskRun
	for _, r := range s.rows {
		if r.Type == runnerapi.TaskTypeRelease && r.Phase == runnerapi.TaskRunSucceeded {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *statefulTaskStore) GetRolloutTask(id uuid.UUID) (*models.TaskRun, error) {
	for i := range s.rows {
		if s.rows[i].ID == id {
			return &s.rows[i], nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}

type statefulApprovalStore struct{ rows []models.PipelineApproval }

func (s *statefulApprovalStore) Create(*models.PipelineApproval) error { return nil }
func (s *statefulApprovalStore) GetByRunAndTask(_ uuid.UUID, taskID uuid.UUID) (*models.PipelineApproval, error) {
	for i := range s.rows {
		if s.rows[i].TaskRunID != nil && *s.rows[i].TaskRunID == taskID {
			return &s.rows[i], nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}
func (s *statefulApprovalStore) Update(*models.PipelineApproval) error { return nil }
func (s *statefulApprovalStore) ListByRun(uuid.UUID) ([]models.PipelineApproval, error) {
	return append([]models.PipelineApproval(nil), s.rows...), nil
}
func (s *statefulApprovalStore) ListPending(int) ([]models.PipelineApproval, error) { return nil, nil }
func (s *statefulApprovalStore) ListCenter(string, string, int) ([]models.PipelineApproval, error) {
	return nil, nil
}

func orchestratorFixture(t *testing.T, status string) (*PipelineRunService, *fakeDispatchStore, *fakePipelineRunStore, uuid.UUID) {
	t.Helper()
	runID, envID := uuid.New(), uuid.New()
	runs := newFakePipelineRunStore()
	run := &models.PipelineRun{
		ID:            runID,
		EnvironmentID: envID,
		CRName:        "pr-orch",
		CRNamespace:   "default",
		Phase:         runnerapi.PipelineRunWaitingApproval,
	}
	require.NoError(t, runs.Create(run))

	gateID := uuid.New()
	tasks := &statefulTaskStore{rows: []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: runID, TaskName: "build", Phase: runnerapi.TaskRunSucceeded},
		{ID: gateID, PipelineRunID: runID, TaskName: "gate", Type: runnerapi.TaskTypeApproval, Phase: runnerapi.TaskRunPending},
		{ID: uuid.New(), PipelineRunID: runID, TaskName: "deploy", Phase: runnerapi.TaskRunPending},
	}}
	approvals := &statefulApprovalStore{rows: []models.PipelineApproval{{
		ID: uuid.New(), RunID: runID, TaskRunID: &gateID, Status: status,
	}}}

	apply := runnerapi.ApplyPipelineRunPayload{
		Name: run.CRName, Namespace: run.CRNamespace, RunID: runID.String(),
		Spec: runnerapi.PipelineRunSpec{Tasks: []runnerapi.PipelineTaskSpec{
			{Name: "build", Type: runnerapi.TaskTypeBuild},
			{Name: "gate", Type: runnerapi.TaskTypeApproval},
			{Name: "deploy", Type: runnerapi.TaskTypeBuild, DependsOn: []string{"gate"}},
		}},
	}
	raw, err := json.Marshal(apply)
	require.NoError(t, err)
	dispatch := newFakeDispatchStore()
	require.NoError(t, dispatch.Create(&models.DispatchJob{
		PipelineRunID: runID, EnvironmentID: envID,
		Payload: datatypes.JSON(raw), Kind: models.DispatchKindApply,
		State: models.DispatchJobCompleted,
	}))

	svc := &PipelineRunService{
		repo: runs, taskRepo: tasks, approvalRepo: approvals,
		dispatchRepo: dispatch,
		environmentMeta: multiEnvMeta{envs: map[uuid.UUID]EnvironmentBinding{
			envID: {ID: envID, Access: "kubeconfig"},
		}},
	}
	return svc, dispatch, runs, runID
}

func TestAdvanceApprovedGateEnqueuesResumeSegment(t *testing.T) {
	svc, dispatch, runs, runID := orchestratorFixture(t, "Approved")

	require.NoError(t, svc.Advance(context.Background(), runID))

	jobs, err := dispatch.ListActiveApplyByRun(runID)
	require.NoError(t, err)
	require.Len(t, jobs, 1, "approved gate must enqueue exactly one resume segment")
	var payload runnerapi.ApplyPipelineRunPayload
	require.NoError(t, json.Unmarshal(jobs[0].Payload, &payload))
	require.ElementsMatch(t, []string{"build", "gate"}, payload.ResumeFrom)
	require.Len(t, payload.Spec.Tasks, 3, "resume keeps the trigger-time DAG verbatim")

	row, err := runs.GetByID(runID)
	require.NoError(t, err)
	require.Equal(t, runnerapi.PipelineRunRunning, row.Phase)
}

func TestAdvanceRejectedGateFailsWholeRun(t *testing.T) {
	svc, dispatch, runs, runID := orchestratorFixture(t, "Rejected")

	require.NoError(t, svc.Advance(context.Background(), runID))

	jobs, err := dispatch.ListActiveApplyByRun(runID)
	require.NoError(t, err)
	require.Empty(t, jobs, "rejection must not enqueue downstream work")
	row, err := runs.GetByID(runID)
	require.NoError(t, err)
	require.Equal(t, runnerapi.PipelineRunFailed, row.Phase)
}
