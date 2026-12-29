package service

// 代际门单测（hub#30 ③）：rerun / redispatch 后旧 exec 容器仍可能发尾帧，
// ApplyStatus 必须按 DispatchJobID 丢弃旧代帧——不写 run phase、不写 task
// status。代际门对旧帧返回 nil（HTTP 200 静默丢弃），所以断言对象是副作用
// 而不是错误码。

import (
	"context"
	"testing"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// recordingTaskRunStore records every SaveStatus call so a test can assert
// that a frame did (or did not) reach the task-status write.
type recordingTaskRunStore struct {
	taskRunStoreWithTask
	saved []runnerapi.TaskRunStatusSummary
}

func (s *recordingTaskRunStore) SaveStatus(_ uuid.UUID, summary runnerapi.TaskRunStatusSummary) error {
	s.saved = append(s.saved, summary)
	return nil
}

// segmentGateService wires a run with two dispatch generations: seg-old (the
// retired segment) and seg-new (the latest one). LatestByRun returns the last
// inserted row, so insertion order == generation order.
func segmentGateService(t *testing.T, run *models.PipelineRun) (*PipelineRunService, *recordingTaskRunStore, uuid.UUID, uuid.UUID) {
	t.Helper()
	rs := &runStoreByCR{fakePipelineRunStore: newFakePipelineRunStore(), run: run}
	_ = rs.Create(run)
	dispatch := newFakeDispatchStore()
	oldRow := &models.DispatchJob{PipelineRunID: run.ID}
	newRow := &models.DispatchJob{PipelineRunID: run.ID}
	if err := dispatch.Create(oldRow); err != nil {
		t.Fatalf("create old dispatch: %v", err)
	}
	if err := dispatch.Create(newRow); err != nil {
		t.Fatalf("create new dispatch: %v", err)
	}
	tasks := &recordingTaskRunStore{}
	svc := &PipelineRunService{
		repo:         rs,
		taskRepo:     tasks,
		dispatchRepo: dispatch,
	}
	return svc, tasks, oldRow.ID, newRow.ID
}

func segmentFrame(run *models.PipelineRun, dispatchJobID string, phase runnerapi.PipelineRunPhase) *runnerapi.StatusUpdatePayload {
	return &runnerapi.StatusUpdatePayload{
		PipelineRunName:      run.CRName,
		PipelineRunNamespace: run.CRNamespace,
		DispatchJobID:        dispatchJobID,
		Phase:                phase,
		Tasks: []runnerapi.TaskRunStatusSummary{
			{Name: "build", Phase: runnerapi.TaskRunFailed},
		},
	}
}

// Stale frame (previous generation) is dropped: run phase stays, no task
// status is written, and the call still returns nil — the caller sees 200.
func TestApplyStatus_StaleSegmentFrameDiscarded(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRName: "pr-gate", CRNamespace: "ns", Phase: runnerapi.PipelineRunRunning}
	svc, tasks, old, _ := segmentGateService(t, run)

	err := svc.ApplyStatus(context.Background(), run.EnvironmentID, segmentFrame(run, old.String(), runnerapi.PipelineRunFailed))
	if err != nil {
		t.Fatalf("stale frame must be discarded silently, got err=%v", err)
	}
	if len(tasks.saved) != 0 {
		t.Fatalf("stale frame must not write task status, got %d SaveStatus calls: %+v", len(tasks.saved), tasks.saved)
	}
	fresh, err := svc.repo.GetByCRNameEnvironment(run.CRName, run.EnvironmentID)
	if err != nil {
		t.Fatalf("reload run: %v", err)
	}
	if fresh.Phase != runnerapi.PipelineRunRunning {
		t.Fatalf("stale frame must not touch run phase: want %s got %s", runnerapi.PipelineRunRunning, fresh.Phase)
	}
}

// Current-generation frame is applied: task status written and run phase
// advanced. Guards the gate against over-matching (dropping live frames).
func TestApplyStatus_CurrentSegmentFrameApplied(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRName: "pr-gate", CRNamespace: "ns", Phase: runnerapi.PipelineRunRunning}
	svc, tasks, _, latest := segmentGateService(t, run)

	if err := svc.ApplyStatus(context.Background(), run.EnvironmentID, segmentFrame(run, latest.String(), runnerapi.PipelineRunFailed)); err != nil {
		t.Fatalf("current frame: %v", err)
	}
	if len(tasks.saved) != 1 || tasks.saved[0].Phase != runnerapi.TaskRunFailed {
		t.Fatalf("current frame must write task status, got %+v", tasks.saved)
	}
	fresh, err := svc.repo.GetByCRNameEnvironment(run.CRName, run.EnvironmentID)
	if err != nil {
		t.Fatalf("reload run: %v", err)
	}
	if fresh.Phase != runnerapi.PipelineRunFailed {
		t.Fatalf("current frame must advance run phase: want %s got %s", runnerapi.PipelineRunFailed, fresh.Phase)
	}
}
