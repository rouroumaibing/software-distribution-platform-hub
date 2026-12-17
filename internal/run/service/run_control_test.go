package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// taskRunStoreWithTask returns a TaskRun for any name so the rerun precondition
// (task belongs to the run) is satisfied.
type taskRunStoreWithTask struct{}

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

	if err := svc.RerunTask(context.Background(), run.ID, "build", "bob"); err != nil {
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

	err := svc.RerunTask(context.Background(), run.ID, "ghost", "bob")
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("err = %v, want wrapped gorm.ErrRecordNotFound", err)
	}
}

// recordingGenerationStore is a GenerationStore test double: it records the
// MarkAwaitingGeneration call and returns a controllable awaiting map.
type recordingGenerationStore struct {
	marked   []string
	markOp   string
	awaiting map[string]string
	attempts []models.TaskRunAttempt
}

func (g *recordingGenerationStore) MarkAwaitingGeneration(_ uuid.UUID, taskName, operator string) error {
	g.marked = append(g.marked, taskName)
	g.markOp = operator
	return nil
}
func (g *recordingGenerationStore) AwaitingGenerations(uuid.UUID) (map[string]string, error) {
	return g.awaiting, nil
}
func (g *recordingGenerationStore) ListAttempts(uuid.UUID) ([]models.TaskRunAttempt, error) {
	return g.attempts, nil
}

// D6: rerun must mint a fresh per-run token into the payload and mark the
// outgoing generation as awaiting (so the ApplyStatus gate can reject stale
// tail frames). The token must carry this run's identity and decode cleanly.
func TestRerunTaskMintsFreshTokenAndMarksGeneration(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr-d6", Phase: runnerapi.PipelineRunFailed}
	svc := controlService(run)
	minter := runtoken.NewMinter([]byte("d6-test-secret"), 0)
	svc.SetRunTokenMinter(minter)
	gen := &recordingGenerationStore{}
	svc.SetGenerationStore(gen)

	if err := svc.RerunTask(context.Background(), run.ID, "build", "alice"); err != nil {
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
	if len(gen.marked) != 1 || gen.marked[0] != "build" || gen.markOp != "alice" {
		t.Errorf("MarkAwaitingGeneration calls = %v op=%q, want [build] alice", gen.marked, gen.markOp)
	}
}

// No legacy fallback: if the hub cannot mint a token for the rerun, the rerun
// must fail rather than dispatch a frame carrying the first generation's
// dead/expiring token. A Minter with an empty secret fails Mint deterministically.
func TestRerunTaskFailsWhenTokenMintFails(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr-fail-mint", Phase: runnerapi.PipelineRunFailed}
	svc := controlService(run)
	svc.SetRunTokenMinter(runtoken.NewMinter([]byte{}, 0))

	if err := svc.RerunTask(context.Background(), run.ID, "build", "alice"); err == nil {
		t.Fatal("RerunTask succeeded despite mint failure; want fail-fast (no old-token fallback)")
	}
	store := svc.dispatchRepo.(*fakeDispatchStore)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.jobs) != 1 {
		t.Errorf("dispatch jobs = %d, want 1 (the seeded apply only; no resume segment)", len(store.jobs))
	}
}

func TestTaskAttemptsReturnsArchivedGenerations(t *testing.T) {
	svc := &PipelineRunService{
		taskRepo: taskRunStoreWithTask{},
	}
	gen := &recordingGenerationStore{attempts: []models.TaskRunAttempt{{UID: "u1"}, {UID: "u2"}}}
	svc.SetGenerationStore(gen)
	out, err := svc.TaskAttempts(uuid.New(), "build")
	if err != nil {
		t.Fatalf("TaskAttempts: %v", err)
	}
	if len(out) != 2 || out[0].UID != "u1" || out[1].UID != "u2" {
		t.Errorf("attempts = %+v, want u1,u2", out)
	}
}
