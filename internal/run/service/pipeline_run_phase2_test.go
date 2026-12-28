package service

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// ---- in-memory fakes for the repository interfaces (no Postgres needed) ----

type fakePipelineRunStore struct {
	mu   sync.Mutex
	runs map[uuid.UUID]*models.PipelineRun
}

func newFakePipelineRunStore() *fakePipelineRunStore {
	return &fakePipelineRunStore{runs: map[uuid.UUID]*models.PipelineRun{}}
}

func (f *fakePipelineRunStore) Create(r *models.PipelineRun) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.ID == uuid.Nil {
		r.ID = uuid.New()
	}
	cp := *r
	f.runs[cp.ID] = &cp
	return nil
}

func (f *fakePipelineRunStore) GetByID(id uuid.UUID) (*models.PipelineRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[id]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *r
	return &cp, nil
}

func (f *fakePipelineRunStore) Update(r *models.PipelineRun) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *r
	f.runs[cp.ID] = &cp
	return nil
}

func (f *fakePipelineRunStore) GetByCRNameTarget(crName string, targetID uuid.UUID) (*models.PipelineRun, error) {
	return nil, gorm.ErrRecordNotFound
}

func (f *fakePipelineRunStore) FindByPipelineID(pipelineID uuid.UUID, p common.Pagination) ([]models.PipelineRun, int64, error) {
	return nil, 0, nil
}

func (f *fakePipelineRunStore) FindAll(p common.Pagination, f2 repository.RunFilter) ([]repository.RunListRow, int64, error) {
	return nil, 0, nil
}

func (f *fakePipelineRunStore) FacetComponents(f2 repository.RunFilter) ([]repository.ComponentFacet, error) {
	return nil, nil
}

func (f *fakePipelineRunStore) FindTimedOut(now time.Time, defaultTimeout time.Duration) ([]models.PipelineRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	terminal := map[string]bool{"Succeeded": true, "Failed": true, "Cancelled": true}
	var out []models.PipelineRun
	for _, r := range f.runs {
		effective := r.TimeoutSeconds
		if effective == 0 && defaultTimeout > 0 {
			effective = int64(defaultTimeout / time.Second)
		}
		if effective <= 0 {
			continue
		}
		if terminal[string(r.Phase)] {
			continue
		}
		start := r.StartTime
		if start == nil {
			t := r.CreatedAt
			start = &t
		}
		if start != nil && now.Sub(*start) > time.Duration(effective)*time.Second {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (f *fakePipelineRunStore) CountActiveByPipeline(pipelineID uuid.UUID, phases []string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, r := range f.runs {
		if r.PipelineID != pipelineID {
			continue
		}
		for _, p := range phases {
			if string(r.Phase) == p {
				n++
				break
			}
		}
	}
	return n, nil
}

func (f *fakePipelineRunStore) FindQueued(limit int) ([]models.PipelineRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []models.PipelineRun
	for _, r := range f.runs {
		if r.Phase == models.PipelineRunPendingQueue {
			out = append(out, *r)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// TransitionPhase gives the fake the phaseCASStore surface so the rerun
// admission CAS can be exercised without a database. It matches on the
// current phase, applies the transition and reports the row count exactly
// like the SQL UPDATE ... WHERE phase IN (?) it stands in for.
func (f *fakePipelineRunStore) TransitionPhase(id uuid.UUID, from []string, phase runnerapi.PipelineRunPhase, message string, completion *time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[id]
	if !ok {
		return 0, gorm.ErrRecordNotFound
	}
	for _, fp := range from {
		if string(r.Phase) == fp {
			r.Phase = phase
			r.Message = message
			if completion != nil {
				r.CompletionTime = completion
			}
			return 1, nil
		}
	}
	return 0, nil
}

type fakeTaskRunStore struct{}

func (f fakeTaskRunStore) ListAttempts(uuid.UUID) ([]models.TaskRunAttempt, error) { return nil, nil }
func (f fakeTaskRunStore) ArchiveAttempt(*models.TaskRun, string, string) error    { return nil }

func (fakeTaskRunStore) Upsert(*models.TaskRun) error { return nil }
func (fakeTaskRunStore) SaveStatus(uuid.UUID, runnerapi.TaskRunStatusSummary) error {
	return nil
}
func (fakeTaskRunStore) GetByRunAndTaskName(uuid.UUID, string) (*models.TaskRun, error) {
	return nil, gorm.ErrRecordNotFound
}
func (fakeTaskRunStore) ListByPipelineRunID(uuid.UUID) ([]models.TaskRun, error) {
	return nil, nil
}

type fakePipelineDefStore struct{ version int }

func (f fakePipelineDefStore) GetByID(uuid.UUID) (*pipelinemodels.Pipeline, error) {
	return &pipelinemodels.Pipeline{Name: "p", Version: f.version, ComponentID: uuid.New()}, nil
}

type fakeStageStore struct{}

func (fakeStageStore) ListByPipelineID(uuid.UUID) ([]pipelinemodels.PipelineStage, error) {
	return []pipelinemodels.PipelineStage{{Name: "stage-1", Sequence: 1}}, nil
}

type fakeTaskTemplateStore struct{}

func (fakeTaskTemplateStore) ListAll() ([]pipelinemodels.PipelineTaskTemplate, error) {
	return nil, nil
}

func (fakeTaskTemplateStore) ListByStageID(uuid.UUID) ([]pipelinemodels.PipelineTaskTemplate, error) {
	return []pipelinemodels.PipelineTaskTemplate{{
		Name:        "task-1",
		Type:        runnerapi.TaskTypeBuild,
		ScriptArgs:  datatypes.JSON("[]"),
		Produces:    datatypes.JSON("[]"),
		Consumes:    datatypes.JSON("[]"),
		RetryPolicy: datatypes.JSON(`{"maxRetries":0}`),
	}}, nil
}

// fakeStageStore yields a stage with the zero ID, so the batched view keys
// on uuid.Nil.
func (s fakeTaskTemplateStore) ListByPipelineID(uuid.UUID) (map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate, error) {
	rows, _ := s.ListByStageID(uuid.Nil)
	return map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate{uuid.Nil: rows}, nil
}

type fakeTargetStore struct {
	status  string
	targets []targetmodels.Target // returned by List; overrides status when non-empty
}

func (f fakeTargetStore) Get(id uuid.UUID) (*targetmodels.Target, error) {
	// 真实 repo 会把整行（含主键）读回来；fake 必须同样回填 ID，否则
	// selectTarget 会返回零值 UUID，让"已解析出的 target"在下游变成空 —— 生产强
	// 审批（B-11）按 target 判生产环境，就会因为这个假阴性被静默跳过。
	for i := range f.targets {
		if f.targets[i].ID == id {
			return &f.targets[i], nil
		}
	}
	return &targetmodels.Target{ID: id, Status: f.status,
		EnvType: targetmodels.EnvTypeKubernetes, AccessMode: targetmodels.TargetAccessModeKubeconfig}, nil
}
func (f fakeTargetStore) List(p common.Pagination) ([]targetmodels.Target, int64, error) {
	if f.targets != nil {
		return f.targets, int64(len(f.targets)), nil
	}
	return nil, 0, nil
}

// newFullTestService wires the service with in-memory fakes so the full
// Trigger (fan-out) / Redispatch paths run without a database.
func newFullTestService(store DispatchJobStore) *PipelineRunService {
	return &PipelineRunService{
		repo:             newFakePipelineRunStore(),
		taskRepo:         fakeTaskRunStore{},
		pipelineRepo:     fakePipelineDefStore{version: 1},
		stageRepo:        fakeStageStore{},
		taskTemplateRepo: fakeTaskTemplateStore{},
		targetSvc:        fakeTargetStore{status: targetmodels.TargetStatusOnline},
		dispatchRepo:     store,
	}
}

// TestTriggerFanoutCreatesOneRunPerTarget: a trigger with TargetIDs fans
// out to one independent run per environment, each with a pending exec row
// stamped for the in-hub executor (nothing is pushed at enqueue time).
func TestTriggerFanoutCreatesOneRunPerTarget(t *testing.T) {
	store := newFakeDispatchStore()
	c1, c2 := uuid.New(), uuid.New()
	svc := newFullTestService(store)

	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		TargetIDs:   []uuid.UUID{c1, c2},
		TriggeredBy: "tester",
	})
	if err != nil {
		t.Fatalf("fanout trigger: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(runs))
	}
	jobs := store.all()
	if len(jobs) != 2 {
		t.Fatalf("expected 2 dispatch jobs, got %d", len(jobs))
	}
	for _, j := range jobs {
		if j.ExecKind != models.ExecKindKubernetes {
			t.Fatalf("job %s exec kind = %q, want kubernetes", j.ID, j.ExecKind)
		}
	}
	seen := map[uuid.UUID]bool{}
	for _, r := range runs {
		seen[r.TargetID] = true
	}
	if !seen[c1] || !seen[c2] {
		t.Fatalf("runs not assigned to both targets: %v", runs)
	}
	for _, j := range jobs {
		if j.State != models.DispatchJobPending {
			t.Fatalf("job %s should stay pending (claim owns the terminal state), got %s", j.ID, j.State)
		}
	}
}

// TestTriggerFanoutPersistsDurableRows: the fan-out rows are durable — each
// run stays Pending and its exec row waits for the executor, so a hub restart
// between enqueue and claim loses nothing.
func TestTriggerFanoutPersistsDurableRows(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)

	c1, c2 := uuid.New(), uuid.New()
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{TargetIDs: []uuid.UUID{c1, c2}})
	if err != nil {
		t.Fatalf("fanout with offline targets must not fail: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(runs))
	}
	for _, r := range runs {
		if r.Phase != runnerapi.PipelineRunPending {
			t.Fatalf("run %s should stay Pending when Runner offline, got %s", r.ID, r.Phase)
		}
	}
	jobs := store.all()
	if len(jobs) != 2 {
		t.Fatalf("expected 2 jobs, got %d", len(jobs))
	}
	for _, j := range jobs {
		if j.State != models.DispatchJobPending {
			t.Fatalf("job must stay pending until claimed: %s (%s)", j.ID, j.State)
		}
	}
}

// TestRedispatchDeadJobRetriesAndDelivers: a run whose dispatch job is dead is
// re-delivered via a fresh exec row carrying the same payload, and the run is
// reset from Failed to Pending. The fresh row stays pending for the executor.
func TestRedispatchDeadJobRetriesAndDelivers(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)

	runID, targetID := uuid.New(), uuid.New()
	if err := svc.repo.Create(&models.PipelineRun{ID: runID, TargetID: targetID, Phase: runnerapi.PipelineRunFailed}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobDead,
		Attempts:      MaxDispatchAttempts,
	}); err != nil {
		t.Fatal(err)
	}

	job, err := svc.Redispatch(context.Background(), runID)
	if err != nil {
		t.Fatalf("redispatch: %v", err)
	}
	if job.State != models.DispatchJobPending {
		t.Fatalf("redispatch job should stay pending (claim owns the terminal state), got %s", job.State)
	}
	if job.ExecKind != models.ExecKindKubernetes {
		t.Fatalf("redispatch exec kind = %q, want kubernetes", job.ExecKind)
	}
	r, err := svc.repo.GetByID(runID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != runnerapi.PipelineRunPending {
		t.Fatalf("run should reset to Pending, got %s", r.Phase)
	}
}

// TestRedispatchMintsFreshRunToken: a dead dispatch job carries the first
// dispatch's per-run token. Redispatch must mint a fresh token into the copied
// payload instead of replaying the old identity (D6 / #30).
func TestRedispatchMintsFreshRunToken(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	minter := runtoken.NewMinter([]byte("redispatch-test-secret"), 0)
	svc.runTokenMinter = minter

	runID, targetID := uuid.New(), uuid.New()
	if err := svc.repo.Create(&models.PipelineRun{ID: runID, TargetID: targetID, Phase: runnerapi.PipelineRunFailed}); err != nil {
		t.Fatal(err)
	}
	old := samplePayload()
	old.RunToken = "sdp_run_old-generation-token"
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       mustMarshal(t, old),
		State:         models.DispatchJobDead,
		Attempts:      MaxDispatchAttempts,
	}); err != nil {
		t.Fatal(err)
	}

	job, err := svc.Redispatch(context.Background(), runID)
	if err != nil {
		t.Fatalf("redispatch: %v", err)
	}
	var fresh runnerapi.ApplyPipelineRunPayload
	if err := json.Unmarshal(job.Payload, &fresh); err != nil {
		t.Fatalf("unmarshal redispatch payload: %v", err)
	}
	if fresh.RunToken == old.RunToken {
		t.Fatalf("redispatch replayed stale run token: %q", fresh.RunToken)
	}
	if !strings.HasPrefix(fresh.RunToken, runtoken.Prefix) {
		t.Fatalf("RunToken = %q, want prefixed fresh token", fresh.RunToken)
	}
	claims, err := minter.Verify(fresh.RunToken, time.Now())
	if err != nil {
		t.Fatalf("Verify fresh redispatch token: %v", err)
	}
	if claims.RunID != runID.String() {
		t.Fatalf("token runID = %q, want %q", claims.RunID, runID)
	}
}

// TestRedispatchFailsWhenTokenMintFails: no legacy fallback to the copied
// stale token. If a fresh token cannot be minted, redispatch must fail and
// leave no new job behind (a Minter with an empty secret fails deterministically).
func TestRedispatchFailsWhenTokenMintFails(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)
	svc.runTokenMinter = runtoken.NewMinter([]byte{}, 0)

	runID, targetID := uuid.New(), uuid.New()
	if err := svc.repo.Create(&models.PipelineRun{ID: runID, TargetID: targetID, Phase: runnerapi.PipelineRunFailed}); err != nil {
		t.Fatal(err)
	}
	dead := samplePayload()
	dead.RunToken = "sdp_run_old-generation-token"
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID, TargetID: targetID,
		Payload: mustMarshal(t, dead), State: models.DispatchJobDead, Attempts: MaxDispatchAttempts,
	}); err != nil {
		t.Fatal(err)
	}

	if job, err := svc.Redispatch(context.Background(), runID); err == nil {
		t.Fatalf("Redispatch succeeded despite mint failure (job=%+v); want fail-fast", job)
	}
	store.mu.Lock()
	jobCount := len(store.order)
	store.mu.Unlock()
	if jobCount != 1 {
		t.Errorf("dispatch jobs = %d, want 1 (original dead job only; no re-delivery)", jobCount)
	}
}

// TestRedispatchStaysPending: Redispatch succeeds by enqueuing a pending exec
// row; the executor claims it on its next tick.
func TestRedispatchStaysPending(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)

	runID, targetID := uuid.New(), uuid.New()
	if err := svc.repo.Create(&models.PipelineRun{ID: runID, TargetID: targetID, Phase: runnerapi.PipelineRunFailed}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobFailed,
		Attempts:      3,
	}); err != nil {
		t.Fatal(err)
	}

	job, err := svc.Redispatch(context.Background(), runID)
	if err != nil {
		t.Fatalf("redispatch: %v", err)
	}
	if job.State != models.DispatchJobPending {
		t.Fatalf("redispatch must stay pending, got %s", job.State)
	}
	r, _ := svc.repo.GetByID(runID)
	if r.Phase != runnerapi.PipelineRunPending {
		t.Fatalf("run should reset to Pending, got %s", r.Phase)
	}
}

// TestRedispatchNoDispatchRecord: a run with no dispatch history can't be
// redelivered; the caller should re-trigger the pipeline instead.
func TestRedispatchNoDispatchRecord(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(store)

	runID := uuid.New()
	if err := svc.repo.Create(&models.PipelineRun{ID: runID, Phase: runnerapi.PipelineRunPending}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Redispatch(context.Background(), runID); err == nil {
		t.Fatal("expected error when run has no dispatch record")
	}
}
