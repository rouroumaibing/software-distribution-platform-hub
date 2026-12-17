package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

var errOffline = errors.New("runner offline")

// fakeDispatcher records NotifyJobs signals and can be toggled to fail.
// Since the §2.6 notify/claim switch the dispatcher carries no payload: it
// only emits the best-effort "work is waiting" ping, and delivery state
// transitions (pending → dispatched) belong exclusively to the claim path.
type fakeDispatcher struct {
	mu         sync.Mutex
	fail       bool
	notified   []uuid.UUID
	localConns map[uuid.UUID]bool // nil = no target has a local connection
}

func (f *fakeDispatcher) HasLocalConn(targetID uuid.UUID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.localConns[targetID]
}

func (f *fakeDispatcher) NotifyJobs(ctx context.Context, targetID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errOffline
	}
	f.notified = append(f.notified, targetID)
	return nil
}

func (f *fakeDispatcher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.notified)
}

// fakeDispatchStore is an in-memory DispatchJobStore for offline unit tests.
type fakeDispatchStore struct {
	mu    sync.Mutex
	jobs  map[uuid.UUID]*models.DispatchJob
	order []uuid.UUID
}

func newFakeDispatchStore() *fakeDispatchStore {
	return &fakeDispatchStore{jobs: map[uuid.UUID]*models.DispatchJob{}}
}

func (s *fakeDispatchStore) Create(j *models.DispatchJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.ID == uuid.Nil {
		j.ID = uuid.New()
	}
	cp := *j
	s.jobs[cp.ID] = &cp
	s.order = append(s.order, cp.ID)
	return nil
}

func (s *fakeDispatchStore) GetByID(id uuid.UUID) (*models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *j
	return &cp, nil
}

func (s *fakeDispatchStore) ListPendingByTarget(targetID uuid.UUID) ([]models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.DispatchJob
	for _, id := range s.order {
		j := s.jobs[id]
		if j.TargetID == targetID && (j.State == models.DispatchJobPending || j.State == models.DispatchJobFailed) {
			out = append(out, *j)
		}
	}
	return out, nil
}

func (s *fakeDispatchStore) MarkDispatching(id uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return 0, gorm.ErrRecordNotFound
	}
	if j.State != models.DispatchJobPending && j.State != models.DispatchJobFailed {
		return 0, nil
	}
	j.State = models.DispatchJobDispatching
	j.Attempts++
	return 1, nil
}

func (s *fakeDispatchStore) MarkDispatched(id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	j.State = models.DispatchJobDispatched
	j.LastError = ""
	j.NextRetryAt = nil
	return nil
}

// MarkPending releases a claimed job back to pending without consuming the
// retry budget (offline-target path, see repository.MarkPending).
func (s *fakeDispatchStore) MarkPending(id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	j.State = models.DispatchJobPending
	j.NextRetryAt = nil
	// Mirror the repository rollback: an offline round must not consume the
	// retry budget (invariants.md §A2).
	if j.Attempts > 0 {
		j.Attempts--
	}
	return nil
}

func (s *fakeDispatchStore) MarkFailed(id uuid.UUID, lastErr string, next time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	j.State = models.DispatchJobFailed
	j.LastError = lastErr
	j.NextRetryAt = &next
	return nil
}

func (s *fakeDispatchStore) MarkDead(id uuid.UUID, lastErr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	j.State = models.DispatchJobDead
	j.LastError = lastErr
	j.NextRetryAt = nil
	return nil
}

func (s *fakeDispatchStore) MarkCompleted(id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil {
		j.State = models.DispatchJobCompleted
		j.NextRetryAt = nil
	}
	return nil
}

func (s *fakeDispatchStore) ListActiveApplyByRun(pipelineRunID uuid.UUID) ([]models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.DispatchJob
	active := map[models.DispatchJobState]bool{
		models.DispatchJobPending:     true,
		models.DispatchJobHeld:        true,
		models.DispatchJobDispatching: true,
		models.DispatchJobDispatched:  true,
	}
	for _, id := range s.order {
		j := s.jobs[id]
		if j.PipelineRunID == pipelineRunID && j.Kind == models.DispatchKindApply && active[j.State] {
			out = append(out, *j)
		}
	}
	return out, nil
}

func (s *fakeDispatchStore) ListDueRetry(now time.Time) ([]models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.DispatchJob
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State == models.DispatchJobFailed && j.NextRetryAt != nil && !j.NextRetryAt.After(now) {
			out = append(out, *j)
		}
	}
	return out, nil
}

func (s *fakeDispatchStore) ListStaleDispatching(cutoff time.Time) ([]models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.DispatchJob
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State == models.DispatchJobDispatching && j.UpdatedAt.Before(cutoff) {
			out = append(out, *j)
		}
	}
	return out, nil
}

func (s *fakeDispatchStore) ListStaleDispatched(cutoff time.Time) ([]models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.DispatchJob
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State == models.DispatchJobDispatched && j.UpdatedAt.Before(cutoff) {
			out = append(out, *j)
		}
	}
	return out, nil
}

func (s *fakeDispatchStore) ListPending(limit int) ([]models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.DispatchJob
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State == models.DispatchJobPending {
			out = append(out, *j)
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// LatestByRun returns the last job inserted for a run (insertion order == created
// order in the fake). Satisfies DispatchJobStore for Redispatch tests.
func (s *fakeDispatchStore) LatestByRun(pipelineRunID uuid.UUID) (*models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found *models.DispatchJob
	for _, id := range s.order {
		j := s.jobs[id]
		if j.PipelineRunID == pipelineRunID {
			cp := *j
			found = &cp
		}
	}
	if found == nil {
		return nil, gorm.ErrRecordNotFound
	}
	return found, nil
}

// ReleaseHeld flips a held (O-41 queued) job back to pending; returns rows
// affected (0 when the job is not in held state).
func (s *fakeDispatchStore) ReleaseHeld(pipelineRunID uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, id := range s.order {
		j := s.jobs[id]
		if j.PipelineRunID == pipelineRunID && j.State == models.DispatchJobHeld {
			j.State = models.DispatchJobPending
			n++
		}
	}
	return n, nil
}

func (s *fakeDispatchStore) all() []models.DispatchJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]models.DispatchJob, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, *s.jobs[id])
	}
	return out
}

func (s *fakeDispatchStore) mustGet(t *testing.T, id uuid.UUID) *models.DispatchJob {
	t.Helper()
	j, err := s.GetByID(id)
	if err != nil {
		t.Fatalf("GetByID(%s): %v", id, err)
	}
	return j
}

func newTestService(disp Dispatcher, store DispatchJobStore) *PipelineRunService {
	return &PipelineRunService{
		dispatcher:    disp,
		dispatchRepo:  store,
		sweepInterval: 20 * time.Millisecond,
	}
}

func samplePayload() *runnerapi.ApplyPipelineRunPayload {
	return &runnerapi.ApplyPipelineRunPayload{
		Name:      "pr-x",
		Namespace: "sdp-run",
		Spec:      runnerapi.PipelineRunSpec{PipelineRef: "p"},
	}
}

func mustMarshal(t *testing.T, v any) datatypes.JSON {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return datatypes.JSON(b)
}

func timePtr(t time.Time) *time.Time { return &t }

// TestTriggerOfflineRunNotFailed: when the Runner is offline, enqueueDispatch
// must NOT fail the trigger — the run stays Pending and a recoverable (failed)
// job is recorded for later redelivery.
func TestTriggerOfflineRunNotFailed(t *testing.T) {
	store := newFakeDispatchStore()
	disp := &fakeDispatcher{fail: true}
	svc := newTestService(disp, store)

	runID, targetID := uuid.New(), uuid.New()
	run := &models.PipelineRun{ID: runID, Phase: runnerapi.PipelineRunPending}

	// Mirror of Trigger's tail: only a persistence error is fatal.
	err := svc.enqueueDispatch(run.ID, targetID, samplePayload())
	if err != nil {
		run.Phase = runnerapi.PipelineRunFailed
	}

	if err != nil {
		t.Fatalf("offline enqueue must not error: %v", err)
	}
	if run.Phase != runnerapi.PipelineRunPending {
		t.Fatalf("run must stay Pending when Runner offline, got %s", run.Phase)
	}
	jobs := store.all()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 dispatch job, got %d", len(jobs))
	}
	if jobs[0].State == models.DispatchJobDispatched {
		t.Fatalf("offline job must not be dispatched, got %s", jobs[0].State)
	}
	if disp.count() != 0 {
		t.Fatalf("dispatcher must not be called when offline, got %d calls", disp.count())
	}
}

// TestDrainTargetNotifiesOnReconnect: a job enqueued while offline gets its
// "work is waiting" signal when the Runner reconnects (DrainTarget). The job
// itself stays pending — the claim path owns the dispatched terminal state.
func TestDrainTargetNotifiesOnReconnect(t *testing.T) {
	store := newFakeDispatchStore()
	targetID := uuid.New()
	disp := &fakeDispatcher{fail: true} // start offline (no local conns)
	svc := newTestService(disp, store)

	runID := uuid.New()
	if err := svc.enqueueDispatch(runID, targetID, samplePayload()); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if disp.count() != 0 {
		t.Fatalf("should be offline, got %d notifies", disp.count())
	}

	// Runner comes online (connection owned by this replica, frames deliver).
	disp.mu.Lock()
	disp.fail = false
	disp.localConns = map[uuid.UUID]bool{targetID: true}
	disp.mu.Unlock()
	if err := svc.DrainTarget(context.Background(), targetID); err != nil {
		t.Fatalf("drain: %v", err)
	}

	jobs := store.all()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}
	// The notify switch changed delivery semantics: the signal went out, the
	// job stays pending until the Runner claims it over HTTP.
	if jobs[0].State != models.DispatchJobPending {
		t.Fatalf("job should stay pending after notify (claim owns the terminal state), got %s", jobs[0].State)
	}
	if disp.count() != 1 || disp.notified[0] != targetID {
		t.Fatalf("dispatcher should signal once for the target, got %v", disp.notified)
	}
}

// TestNotifySkippedKeepsJobPending: a notify aimed at a target without a
// local connection is skipped silently (claim poller recovers), and the job
// remains untouched — no attempts consumed, no state written.
func TestNotifySkippedKeepsJobPending(t *testing.T) {
	store := newFakeDispatchStore()
	disp := &fakeDispatcher{} // no local conns
	svc := newTestService(disp, store)

	runID, targetID := uuid.New(), uuid.New()
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobPending,
	}); err != nil {
		t.Fatal(err)
	}
	jobID := store.all()[0].ID

	// Notify attempts never fail and never mutate the job.
	for i := 0; i < 5; i++ {
		if err := svc.tryDeliver(context.Background(), jobID); err != nil {
			t.Fatalf("notify must never error on the skipped path (attempt %d): %v", i, err)
		}
	}
	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobPending {
		t.Fatalf("job must stay pending after skipped notifies, got %s", j.State)
	}
	if j.Attempts != 0 {
		t.Fatalf("skipped notifies must not consume attempts, got %d", j.Attempts)
	}
	if disp.count() != 0 {
		t.Fatalf("no signal may be emitted without a local connection, got %d", disp.count())
	}

	// A dispatched job is a no-op on further notify rounds.
	disp.mu.Lock()
	disp.localConns = map[uuid.UUID]bool{targetID: true}
	disp.mu.Unlock()
	if err := store.MarkDispatched(jobID); err != nil {
		t.Fatal(err)
	}
	if err := svc.tryDeliver(context.Background(), jobID); err != nil {
		t.Fatalf("dispatched job notify should be a no-op, got %v", err)
	}
	if disp.count() != 0 {
		t.Fatalf("no signal may be emitted for an already-dispatched job, got %d", disp.count())
	}
}

// TestSweepPendingNotifiesDueJobs: the background sweeper signals failed jobs
// whose backoff has elapsed (legacy rows from the push era) once the Runner
// is reachable; the claim path owns the terminal state.
func TestSweepPendingNotifiesDueJobs(t *testing.T) {
	store := newFakeDispatchStore()
	targetID := uuid.New()
	disp := &fakeDispatcher{fail: false, localConns: map[uuid.UUID]bool{targetID: true}}
	svc := newTestService(disp, store)

	runID := uuid.New()
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobFailed,
		Attempts:      3,
		LastError:     "boom",
		NextRetryAt:   timePtr(time.Now().Add(-time.Second)),
	}); err != nil {
		t.Fatal(err)
	}
	jobID := store.all()[0].ID

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.SweepPending(ctx); close(done) }()

	// Explicit condition wait: poll the notify record with a bounded tick
	// instead of a bare sleep loop.
	require.Eventually(t, func() bool {
		return disp.count() == 1
	}, 2*time.Second, 10*time.Millisecond, "sweeper did not notify due job in time")
	cancel()
	<-done

	if disp.count() != 1 || disp.notified[0] != targetID {
		t.Fatalf("expected 1 notify from sweeper for the target, got %v", disp.notified)
	}
	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobFailed {
		t.Fatalf("sweep notify must not mutate the job (claim owns terminal state), got %s", j.State)
	}
}
