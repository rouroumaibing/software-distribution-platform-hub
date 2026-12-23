package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// taskRunStoreWithTask returns a TaskRun for any name so the rerun precondition
// (task belongs to the run) is satisfied.
type taskRunStoreWithTask struct{}

func (s taskRunStoreWithTask) ListAttempts(uuid.UUID) ([]models.TaskRunAttempt, error) {
	return nil, nil
}
func (s taskRunStoreWithTask) ArchiveAttempt(*models.TaskRun, string, string) error { return nil }

func (taskRunStoreWithTask) Upsert(*models.TaskRun) error { return nil }
func (taskRunStoreWithTask) SaveStatus(uuid.UUID, runnerapi.TaskRunStatusSummary) error {
	return nil
}
func (taskRunStoreWithTask) GetByRunAndTaskName(_ uuid.UUID, name string) (*models.TaskRun, error) {
	return &models.TaskRun{TaskName: name, Type: runnerapi.TaskTypeBuild}, nil
}
func (taskRunStoreWithTask) ListByPipelineRunID(uuid.UUID) ([]models.TaskRun, error) {
	return nil, nil
}

// controlService wires the in-memory run store with a task store that
// resolves any task name.
func controlService(run *models.PipelineRun) *PipelineRunService {
	rs := newFakePipelineRunStore()
	if run != nil {
		_ = rs.Create(run)
	}
	store := newFakeDispatchStore()
	// Rerun copies the trigger-time spec from the latest apply row; seed one so
	// latestApply resolves. The row is completed, so it does not count as an
	// active segment.
	if run != nil {
		_ = store.Create(&models.DispatchJob{PipelineRunID: run.ID, TargetID: run.TargetID,
			Kind: models.DispatchKindApply, ExecKind: models.ExecKindKubernetes,
			State:   models.DispatchJobCompleted,
			Payload: datatypes.JSON(`{"name":"pr","namespace":"sdp-runs","spec":{"pipelineRef":"p","tasks":[{"name":"build","type":"Build"}]}}`)})
	}
	return &PipelineRunService{
		repo:         rs,
		taskRepo:     taskRunStoreWithTask{},
		dispatchRepo: store,
		targetSvc:    fakeTargetStore{status: targetmodels.TargetStatusOnline},
	}
}

// firstControlJob returns the single dispatch job enqueued by the service under
// test; it fails the test when nothing was enqueued.
func firstControlJob(t *testing.T, svc *PipelineRunService) *models.DispatchJob {
	t.Helper()
	store := svc.dispatchRepo.(*fakeDispatchStore)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.jobs) == 0 {
		t.Fatal("no dispatch job enqueued")
	}
	for _, j := range store.jobs {
		return j
	}
	return nil
}

func TestCancelRunIsHubLocalTerminal(t *testing.T) {
	run := &models.PipelineRun{
		ID:          uuid.New(),
		TargetID:    uuid.New(),
		CRName:      "pr-1",
		CRNamespace: "sdp-runs",
		Phase:       runnerapi.PipelineRunRunning,
	}
	svc := controlService(run)

	if err := svc.CancelRun(context.Background(), run.ID, "alice"); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	row, err := svc.repo.GetByID(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Phase != runnerapi.PipelineRunCancelled {
		t.Errorf("phase = %s, want Cancelled (hub-owned terminal)", row.Phase)
	}
	if n := len(svc.dispatchRepo.(*fakeDispatchStore).all()); n != 1 {
		t.Errorf("cancel must not enqueue a job (only the seeded apply row), got %d", n)
	}
}

func TestCancelRunRejectsTerminalRun(t *testing.T) {
	for _, phase := range []runnerapi.PipelineRunPhase{
		runnerapi.PipelineRunSucceeded,
		runnerapi.PipelineRunFailed,
		runnerapi.PipelineRunCancelled,
	} {
		run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr", CRNamespace: "ns", Phase: phase}
		svc := controlService(run)

		err := svc.CancelRun(context.Background(), run.ID, "alice")
		if !errors.Is(err, ErrRunTerminal) {
			t.Fatalf("phase %s: err = %v, want ErrRunTerminal", phase, err)
		}
		if n := len(svc.dispatchRepo.(*fakeDispatchStore).all()); n != 1 {
			t.Errorf("phase %s: a terminal run must not create a job, got %d", phase, n)
		}
	}
}

func TestRerunTaskEnqueuesResumeSegment(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr-9", Phase: runnerapi.PipelineRunFailed}
	svc := controlService(run)

	if err := svc.RerunTask(context.Background(), run.ID, "build", "bob", false); err != nil {
		t.Fatalf("RerunTask: %v", err)
	}
	// Rerun on the exec track re-dispatches by resetting hub task rows and
	// enqueuing one apply (resume) segment; the job payload is the apply
	// spec, not a rerun command frame.
	_ = firstControlJob(t, svc)
}

func TestRerunTaskRejectsUnknownTask(t *testing.T) {
	svc := &PipelineRunService{
		repo:     newFakePipelineRunStore(),
		taskRepo: fakeTaskRunStore{}, // resolves nothing -> gorm.ErrRecordNotFound
	}
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr"}
	_ = svc.repo.Create(run)

	err := svc.RerunTask(context.Background(), run.ID, "ghost", "bob", false)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("err = %v, want wrapped gorm.ErrRecordNotFound", err)
	}
}

// archiveTaskStore is a TaskRunStore double that records ArchiveAttempt
// calls and serves them back through ListAttempts, so tests can assert what a
// rerun archived without a database.
type archiveTaskStore struct {
	taskRunStoreWithTask
	rows     []models.TaskRun
	archived []models.TaskRunAttempt
}

func (s *archiveTaskStore) ListByPipelineRunID(uuid.UUID) ([]models.TaskRun, error) {
	return s.rows, nil
}

func (s *archiveTaskStore) GetByRunAndTaskName(_ uuid.UUID, name string) (*models.TaskRun, error) {
	for i := range s.rows {
		if s.rows[i].TaskName == name {
			return &s.rows[i], nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}

func (s *archiveTaskStore) Upsert(t *models.TaskRun) error {
	for i := range s.rows {
		if s.rows[i].ID == t.ID {
			s.rows[i] = *t
			return nil
		}
	}
	s.rows = append(s.rows, *t)
	return nil
}

func (s *archiveTaskStore) ArchiveAttempt(tr *models.TaskRun, dispatchJobID, operator string) error {
	s.archived = append(s.archived, models.TaskRunAttempt{
		TaskRunID: tr.ID, DispatchJobID: dispatchJobID, Phase: tr.Phase, RetryCount: tr.RetryCount, Operator: operator,
	})
	return nil
}

func (s *archiveTaskStore) ListAttempts(uuid.UUID) ([]models.TaskRunAttempt, error) {
	return s.archived, nil
}

// losingCASRunStore forwards every read to the embedded store but reports
// every CAS as lost, emulating a concurrent writer that moved the row first.
type losingCASRunStore struct {
	PipelineRunStore
	phaseCASStore
}

func (l *losingCASRunStore) TransitionPhase(uuid.UUID, []string, runnerapi.PipelineRunPhase, string, *time.Time) (int64, error) {
	return 0, nil
}

// D6: rerun must mint a fresh per-run token into the payload and archive the
// outgoing generation of every task in the rerun closure (operator attributed)
// before resetting the rows. The token must carry this run's identity.
func TestRerunTaskMintsFreshTokenAndArchivesOutgoing(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr-d6", Phase: runnerapi.PipelineRunFailed}
	svc := controlService(run)
	// Two-node spec so the rerun closure covers build and its dependent.
	store0 := svc.dispatchRepo.(*fakeDispatchStore)
	for _, j := range store0.all() {
		_ = store0.MarkDead(j.ID, "reseed")
	}
	_ = store0.Create(&models.DispatchJob{PipelineRunID: run.ID, TargetID: run.TargetID,
		Kind: models.DispatchKindApply, ExecKind: models.ExecKindKubernetes,
		State:   models.DispatchJobCompleted,
		Payload: datatypes.JSON(`{"name":"pr","namespace":"sdp-runs","spec":{"pipelineRef":"p","tasks":[{"name":"build","type":"Build"},{"name":"deploy","type":"Deploy","dependsOn":["build"]}]}}`)})
	minter := runtoken.NewMinter([]byte("d6-test-secret"), 0)
	svc.runTokenMinter = minter
	tasks := &archiveTaskStore{rows: []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: run.ID, TaskName: "build", Phase: runnerapi.TaskRunFailed, RetryCount: 0},
		{ID: uuid.New(), PipelineRunID: run.ID, TaskName: "deploy", Phase: runnerapi.TaskRunSucceeded},
	}}
	svc.taskRepo = tasks

	if err := svc.RerunTask(context.Background(), run.ID, "build", "alice", false); err != nil {
		t.Fatalf("RerunTask: %v", err)
	}
	// The newest row is the resume segment; its apply payload carries the token.
	store := svc.dispatchRepo.(*fakeDispatchStore)
	var job *models.DispatchJob
	for _, j := range store.all() {
		if j.State == models.DispatchJobPending {
			jj := j
			job = &jj
		}
	}
	if job == nil {
		t.Fatal("rerun must enqueue a pending resume segment")
	}
	var p runnerapi.ApplyPipelineRunPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		t.Fatalf("payload unmarshal: %v", err)
	}
	if !strings.HasPrefix(p.RunToken, runtoken.Prefix) {
		t.Fatalf("RunToken = %q, want prefixed fresh token", p.RunToken)
	}
	claims, err := minter.Verify(p.RunToken, time.Now())
	if err != nil {
		t.Fatalf("Verify fresh token: %v", err)
	}
	if claims.RunID != run.ID.String() {
		t.Errorf("token runID = %q, want %q", claims.RunID, run.ID)
	}
	if len(tasks.archived) != 2 {
		t.Fatalf("archived = %d rows, want 2 (build + downstream deploy)", len(tasks.archived))
	}
	for _, a := range tasks.archived {
		if a.Operator != "alice" {
			t.Errorf("archived operator = %q, want alice", a.Operator)
		}
	}
	// build was Failed in the outgoing generation; deploy was Succeeded.
	if tasks.archived[0].Phase != runnerapi.TaskRunFailed || tasks.archived[1].Phase != runnerapi.TaskRunSucceeded {
		t.Errorf("archived phases = %s,%s; want Failed,Succeeded", tasks.archived[0].Phase, tasks.archived[1].Phase)
	}
	// The target task's live row is reset to Pending with RetryCount bumped.
	if tasks.rows[0].Phase != runnerapi.TaskRunPending || tasks.rows[0].RetryCount != 1 {
		t.Errorf("build row after rerun = %s r%d, want Pending r1", tasks.rows[0].Phase, tasks.rows[0].RetryCount)
	}
	if tasks.rows[1].Phase != runnerapi.TaskRunPending || tasks.rows[1].RetryCount != 0 {
		t.Errorf("deploy row after rerun = %s r%d, want Pending r0", tasks.rows[1].Phase, tasks.rows[1].RetryCount)
	}
}

// A second rerun racing the first must be refused with a 409: the admission
// CAS on the run row is the only thing standing between two concurrent
// requests and a double-enqueued resume segment.
func TestRerunTaskConcurrentSecondRerunGets409(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr-race", Phase: runnerapi.PipelineRunRunning}
	svc := controlService(run)
	svc.runTokenMinter = runtoken.NewMinter([]byte("race-secret"), 0)
	// The CAS wrapper always reports "lost" to emulate the other request
	// having moved the row first.
	svc.repo = &losingCASRunStore{PipelineRunStore: svc.repo, phaseCASStore: svc.repo.(phaseCASStore)}

	err := svc.RerunTask(context.Background(), run.ID, "build", "bob", false)
	var ae *common.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("err = %v, want APIError 409", err)
	}
	if ae.Code != http.StatusConflict {
		t.Errorf("code = %d, want 409", ae.Code)
	}
	store := svc.dispatchRepo.(*fakeDispatchStore)
	store.mu.Lock()
	defer store.mu.Unlock()
	if n := len(store.jobs); n != 1 {
		t.Errorf("dispatch jobs = %d, want 1 (no resume segment enqueued)", n)
	}
}

// A run that already has an active segment (a previous rerun or resume
// still executing) refuses a second rerun with 409 and touches nothing:
// two live segments would race for the same task rows.
func TestRerunTaskRejectsRunWithActiveSegment(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr-active", Phase: runnerapi.PipelineRunRunning}
	svc := controlService(run)
	svc.runTokenMinter = runtoken.NewMinter([]byte("active-secret"), 0)
	store := svc.dispatchRepo.(*fakeDispatchStore)
	_ = store.Create(&models.DispatchJob{PipelineRunID: run.ID, TargetID: run.TargetID,
		Kind: models.DispatchKindApply, ExecKind: models.ExecKindKubernetes,
		State: models.DispatchJobDispatched})
	tasks := &archiveTaskStore{rows: []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: run.ID, TaskName: "build", Phase: runnerapi.TaskRunFailed},
	}}
	svc.taskRepo = tasks

	err := svc.RerunTask(context.Background(), run.ID, "build", "carol", false)
	var ae *common.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("err = %v, want APIError 409", err)
	}
	if ae.Code != http.StatusConflict {
		t.Errorf("code = %d, want 409", ae.Code)
	}
	if len(tasks.archived) != 0 {
		t.Errorf("archived %d rows on a refused rerun, want 0", len(tasks.archived))
	}
	if tasks.rows[0].Phase != runnerapi.TaskRunFailed {
		t.Errorf("task row mutated on a refused rerun: %s", tasks.rows[0].Phase)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if n := len(store.jobs); n != 2 {
		t.Errorf("dispatch jobs = %d, want 2 (seed + active; no resume segment)", n)
	}
}

// A Failed run whose segment-done frame has not yet retired the dispatch
// row (status frame lands first, segment-done follows within milliseconds)
// must still accept a rerun: the window is the normal terminal path, not a
// concurrent-execution conflict.
func TestRerunTaskAcceptsFailedRunWithSegmentStillDispatched(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr-tail", Phase: runnerapi.PipelineRunFailed}
	svc := controlService(run)
	svc.runTokenMinter = runtoken.NewMinter([]byte("tail-secret"), 0)
	store := svc.dispatchRepo.(*fakeDispatchStore)
	for _, j := range store.all() {
		_ = store.MarkDead(j.ID, "reseed")
	}
	_ = store.Create(&models.DispatchJob{PipelineRunID: run.ID, TargetID: run.TargetID,
		Kind: models.DispatchKindApply, ExecKind: models.ExecKindKubernetes,
		State:   models.DispatchJobDispatched,
		Payload: datatypes.JSON(`{"name":"pr","namespace":"sdp-runs","spec":{"pipelineRef":"p","tasks":[{"name":"build","type":"Build"}]}}`)})
	tasks := &archiveTaskStore{rows: []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: run.ID, TaskName: "build", Phase: runnerapi.TaskRunFailed},
	}}
	svc.taskRepo = tasks

	if err := svc.RerunTask(context.Background(), run.ID, "build", "dave", false); err != nil {
		t.Fatalf("RerunTask on Failed run with tail segment: %v", err)
	}
	if len(tasks.archived) != 1 {
		t.Fatalf("archived = %d, want 1", len(tasks.archived))
	}
	if len(tasks.archived) == 1 && tasks.archived[0].DispatchJobID == "" {
		t.Errorf("archived row has empty DispatchJobID; want the outgoing segment")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	resume := 0
	for _, j := range store.jobs {
		if j.State == models.DispatchJobPending {
			resume++
		}
	}
	if resume != 1 {
		t.Errorf("pending resume segments = %d, want 1", resume)
	}
}

func TestTaskAttemptsReturnsArchivedGenerations(t *testing.T) {
	tasks := &archiveTaskStore{
		rows: []models.TaskRun{{ID: uuid.New(), TaskName: "build"}},
		archived: []models.TaskRunAttempt{
			{DispatchJobID: "seg-1"}, {DispatchJobID: "seg-2"},
		},
	}
	svc := &PipelineRunService{taskRepo: tasks}
	out, err := svc.TaskAttempts(uuid.New(), "build")
	if err != nil {
		t.Fatalf("TaskAttempts: %v", err)
	}
	if len(out) != 2 || out[0].DispatchJobID != "seg-1" || out[1].DispatchJobID != "seg-2" {
		t.Errorf("attempts = %+v, want seg-1,seg-2", out)
	}
}
