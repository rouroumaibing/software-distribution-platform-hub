package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// execApprovalStore is a PipelineApprovalStore + approvalClaimStore with a
// single pending approval row, so the timeout sweep can drive the hub-local
// orchestrator end to end (no WS runner, no control job).
type execApprovalStore struct {
	rows []models.PipelineApproval
}

func (s *execApprovalStore) Create(a *models.PipelineApproval) error {
	s.rows = append(s.rows, *a)
	return nil
}
func (s *execApprovalStore) GetByRunAndTask(_, taskRunID uuid.UUID) (*models.PipelineApproval, error) {
	for i := range s.rows {
		if s.rows[i].TaskRunID != nil && *s.rows[i].TaskRunID == taskRunID {
			return &s.rows[i], nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}
func (s *execApprovalStore) Update(a *models.PipelineApproval) error {
	for i := range s.rows {
		if s.rows[i].ID == a.ID {
			s.rows[i] = *a
		}
	}
	return nil
}
func (s *execApprovalStore) ListByRun(uuid.UUID) ([]models.PipelineApproval, error) {
	return append([]models.PipelineApproval(nil), s.rows...), nil
}
func (s *execApprovalStore) ListPending(int) ([]models.PipelineApproval, error) {
	var pending []models.PipelineApproval
	for _, r := range s.rows {
		if r.Status == "Pending" {
			pending = append(pending, r)
		}
	}
	return pending, nil
}
func (s *execApprovalStore) ListCenter(string, string, int) ([]models.PipelineApproval, error) {
	return nil, nil
}
func (s *execApprovalStore) ClaimDecision(id uuid.UUID, status, approver, comment string, decidedAt time.Time) (int64, error) {
	for i := range s.rows {
		if s.rows[i].ID == id && s.rows[i].Status == "Pending" {
			s.rows[i].Status = status
			s.rows[i].Approver = approver
			s.rows[i].DecisionComment = comment
			s.rows[i].DecidedAt = &decidedAt
			return 1, nil
		}
	}
	return 0, nil
}
func (s *execApprovalStore) ReleaseAutoClaim(id uuid.UUID, autoApprover string) error {
	for i := range s.rows {
		if s.rows[i].ID == id && s.rows[i].Approver == autoApprover {
			s.rows[i].Status = "Pending"
			s.rows[i].Approver = ""
			s.rows[i].DecidedAt = nil
		}
	}
	return nil
}

type execTimeoutStageStore struct{}

// execTimeoutStageID is shared by the stage store and the template store so
// the batched template view can be keyed by it.
var execTimeoutStageID = uuid.New()

func (execTimeoutStageStore) ListByPipelineID(uuid.UUID) ([]pipelinemodels.PipelineStage, error) {
	return []pipelinemodels.PipelineStage{{ID: execTimeoutStageID, Name: "gate"}}, nil
}

type execTimeoutTemplateStore struct{ timeout int }

func (execTimeoutTemplateStore) ListAll() ([]pipelinemodels.PipelineTaskTemplate, error) {
	return nil, nil
}
func (s execTimeoutTemplateStore) ListByStageID(uuid.UUID) ([]pipelinemodels.PipelineTaskTemplate, error) {
	cfg, _ := json.Marshal(map[string]int{"requiredApprovals": 1, "timeoutSeconds": s.timeout})
	return []pipelinemodels.PipelineTaskTemplate{{
		Name: "gate", Type: runnerapi.TaskTypeApproval, ApprovalConfig: datatypes.JSON(cfg),
	}}, nil
}

func (s execTimeoutTemplateStore) ListByPipelineID(uuid.UUID) (map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate, error) {
	rows, _ := s.ListByStageID(uuid.Nil)
	return map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate{execTimeoutStageID: rows}, nil
}

// TestApprovalTimeoutExecFailsRunLocally is the exec-channel regression for
// the approval-timeout断链: with no runner to relay to, the sweep must claim
// the approval, let the hub orchestrator read it as a rejection and fail the
// whole run — and must NOT enqueue a legacy approve control job.
func TestApprovalTimeoutExecFailsRunLocally(t *testing.T) {
	runID, targetID, gateID := uuid.New(), uuid.New(), uuid.New()

	runs := newFakePipelineRunStore()
	require.NoError(t, runs.Create(&models.PipelineRun{
		ID: runID, PipelineID: uuid.New(), EnvironmentID: targetID, CRName: "pr-timeout-exec",
		Phase: runnerapi.PipelineRunWaitingApproval,
	}))
	actualRunID := runID

	tasks := &statefulTaskStore{rows: []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: actualRunID, TaskName: "build", Phase: runnerapi.TaskRunSucceeded},
		{ID: gateID, PipelineRunID: actualRunID, TaskName: "gate", Type: runnerapi.TaskTypeApproval, Phase: runnerapi.TaskRunPending},
	}}
	approvals := &execApprovalStore{rows: []models.PipelineApproval{{
		ID: uuid.New(), RunID: actualRunID, TaskRunID: &gateID, Status: "Pending",
		CreatedAt: time.Now().Add(-10 * time.Minute),
	}}}

	apply := runnerapi.ApplyPipelineRunPayload{
		Name: "pr-timeout-exec", RunID: actualRunID.String(),
		Spec: runnerapi.PipelineRunSpec{Tasks: []runnerapi.PipelineTaskSpec{
			{Name: "build", Type: runnerapi.TaskTypeBuild},
			{Name: "gate", Type: runnerapi.TaskTypeApproval},
		}},
	}
	raw, err := json.Marshal(apply)
	require.NoError(t, err)
	dispatch := newFakeDispatchStore()
	require.NoError(t, dispatch.Create(&models.DispatchJob{
		PipelineRunID: actualRunID, EnvironmentID: targetID,
		Payload: datatypes.JSON(raw), Kind: models.DispatchKindApply,
		State: models.DispatchJobCompleted,
	}))

	svc := &PipelineRunService{
		repo: runs, taskRepo: tasks, approvalRepo: approvals,
		dispatchRepo: dispatch,
		stageRepo:    execTimeoutStageStore{}, taskTemplateRepo: execTimeoutTemplateStore{timeout: 60},
	}

	closed, err := svc.SweepApprovalTimeouts(context.Background(), time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, closed, "the expired approval must be auto-closed")

	// The claim stamped a non-Approved decision; orchestrator reads it as a
	// rejection and fails the whole run (ruling A).
	row, err := runs.GetByID(actualRunID)
	require.NoError(t, err)
	require.Equal(t, runnerapi.PipelineRunFailed, row.Phase)

	// The timeout decision is hub-local: no new dispatch row of any kind is
	// created beyond the seeded completed apply segment.
	require.Len(t, dispatch.all(), 1, "an approval timeout must not enqueue any dispatch row")
	require.Equal(t, AutoTimeoutApprover, approvals.rows[0].Approver)
}
