package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

type fakeStore struct {
	pending []runmodels.DispatchJob
	casWin  bool
	// active is what CountActiveExec reports: rows the cluster has in
	// flight (dispatching + dispatched). Concurrency-gate tests set it.
	active int64
	// onClaim, when set, runs after a successful CAS; the wake tests use
	// it to drop the claimed row so a driven Run loop does not re-claim it.
	onClaim  func()
	launched map[uuid.UUID]string
	failed   []uuid.UUID
	dead     []uuid.UUID
	stale    []runmodels.DispatchJob
	// staleDispatched feeds the hub#113 liveness probe; touched records
	// which rows were confirmed alive and refreshed.
	staleDispatched []runmodels.DispatchJob
	touched         []uuid.UUID
}

func newFakeStore(rows ...runmodels.DispatchJob) *fakeStore {
	return &fakeStore{pending: rows, casWin: true, launched: map[uuid.UUID]string{}}
}

func (f *fakeStore) ListPendingExec(limit int) ([]runmodels.DispatchJob, error) {
	if len(f.pending) > limit {
		return f.pending[:limit], nil
	}
	return f.pending, nil
}

func (f *fakeStore) CountActiveExec() (int64, error) { return f.active, nil }

func (f *fakeStore) MarkDispatching(id uuid.UUID) (int64, error) {
	if !f.casWin {
		return 0, nil
	}
	if f.onClaim != nil {
		f.onClaim()
	}
	return 1, nil
}

func (f *fakeStore) MarkLaunched(id uuid.UUID, podRef string) error {
	if podRef == "" {
		return errors.New("empty ref")
	}
	f.launched[id] = podRef
	return nil
}

func (f *fakeStore) MarkFailed(id uuid.UUID, lastErr string, nextRetryAt time.Time) error {
	f.failed = append(f.failed, id)
	return nil
}

func (f *fakeStore) MarkDead(id uuid.UUID, lastErr string) error {
	f.dead = append(f.dead, id)
	return nil
}

func (f *fakeStore) ListStaleDispatching(cutoff time.Time) ([]runmodels.DispatchJob, error) {
	return f.stale, nil
}

func (f *fakeStore) ListStaleDispatched(cutoff time.Time) ([]runmodels.DispatchJob, error) {
	return f.staleDispatched, nil
}

func (f *fakeStore) TouchDispatched(_ context.Context, id uuid.UUID) error {
	f.touched = append(f.touched, id)
	return nil
}

type fakeResolver struct{ err error }

func (f *fakeResolver) ResolveConn(ctx context.Context, job runmodels.DispatchJob) (TargetConn, error) {
	if f.err != nil {
		return TargetConn{}, f.err
	}
	return TargetConn{KubeConfig: []byte("apiVersion: v1")}, nil
}

type fakeDriver struct {
	launchErr error
	launched  []string
	deleted   []string
	next      PodRef
	// exists drives the liveness probe: names present are alive. A nil map
	// with existsErr set models a lookup failure.
	exists    map[string]bool
	existsErr error
	probed    []string
}

func (f *fakeDriver) Launch(ctx context.Context, job ExecutableJob) (PodRef, error) {
	if f.launchErr != nil {
		return PodRef{}, f.launchErr
	}
	f.launched = append(f.launched, job.JobID.String())
	return f.next, nil
}

func (f *fakeDriver) Terminate(ctx context.Context, ref PodRef) error {
	f.deleted = append(f.deleted, ref.String())
	return nil
}

func (f *fakeDriver) Exists(ctx context.Context, ref PodRef) (bool, error) {
	f.probed = append(f.probed, ref.String())
	if f.existsErr != nil {
		return false, f.existsErr
	}
	return f.exists[ref.String()], nil
}

func execJob(mut func(*runmodels.DispatchJob)) runmodels.DispatchJob {
	j := runmodels.DispatchJob{
		ID:            uuid.New(),
		PipelineRunID: uuid.New(),
		TargetID:      uuid.New(),
		State:         runmodels.DispatchJobPending,
		ExecKind:      runmodels.ExecKindKubernetes,
	}
	if mut != nil {
		mut(&j)
	}
	return j
}

func testExecutor(store DispatchStore, driver JobDriver, resolver ConnResolver) *Executor {
	e := NewExecutor(store, resolver, driver, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://www.sdpworkflow.com",
	})
	return e
}

func TestRunExecutionRound_GateBlocksStandby(t *testing.T) {
	e := testExecutor(newFakeStore(execJob(nil)), &fakeDriver{}, &fakeResolver{})
	e.SetSweepGate(func() bool { return false })

	n, err := e.RunExecutionRound(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("standby must launch nothing: n=%d err=%v", n, err)
	}
}

func TestRunExecutionRound_LaunchesClaimedRows(t *testing.T) {
	rows := []runmodels.DispatchJob{execJob(nil), execJob(nil), execJob(nil)}
	store := newFakeStore(rows...)
	driver := &fakeDriver{next: PodRef{Namespace: "sdp-workflow", Name: "job-1"}}
	e := testExecutor(store, driver, &fakeResolver{})

	n, err := e.RunExecutionRound(context.Background())
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(driver.launched) != 3 || len(store.launched) != 3 {
		t.Fatalf("launched=%d marked=%d", len(driver.launched), len(store.launched))
	}
	for id := range store.launched {
		if !strings.HasPrefix(store.launched[id], "sdp-workflow/") {
			t.Errorf("pod ref %q missing namespace prefix", store.launched[id])
		}
	}
}

func TestRunExecutionRound_CasLoseSkipsRow(t *testing.T) {
	store := newFakeStore(execJob(nil))
	store.casWin = false
	driver := &fakeDriver{}
	e := testExecutor(store, driver, &fakeResolver{})

	n, err := e.RunExecutionRound(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("CAS loser must skip: n=%d err=%v", n, err)
	}
	if len(driver.launched) != 0 {
		t.Fatal("no Job may be created when the CAS is lost")
	}
}

func TestLaunch_ResolveFailureSchedulesRetry(t *testing.T) {
	store := newFakeStore(execJob(nil))
	driver := &fakeDriver{}
	e := testExecutor(store, driver, &fakeResolver{err: errors.New("no credential")})

	_ = e.launch(context.Background(), store.pending[0])
	if len(store.failed) != 1 {
		t.Fatalf("resolve failure must mark failed, got %v", store.failed)
	}
	if len(store.dead) != 0 {
		t.Fatal("a first failure must not retire the row")
	}
}

func TestLaunch_AttemptsExhaustedRetiresDead(t *testing.T) {
	row := execJob(func(j *runmodels.DispatchJob) { j.Attempts = maxExecAttempts })
	store := newFakeStore(row)
	driver := &fakeDriver{launchErr: errors.New("apiserver down")}
	e := testExecutor(store, driver, &fakeResolver{})

	_ = e.launch(context.Background(), row)
	if len(store.dead) != 1 {
		t.Fatalf("exhausted attempts must retire dead, got dead=%v failed=%v", store.dead, store.failed)
	}
}

func TestLaunch_MarkLaunchedFailureTerminatesJob(t *testing.T) {
	base := newFakeStore(execJob(nil))
	store := &markBrokenStore{base}
	driver := &fakeDriver{next: PodRef{Namespace: "ns", Name: "j"}}
	e := testExecutor(store, driver, &fakeResolver{})

	_ = e.launch(context.Background(), base.pending[0])
	if len(driver.deleted) != 1 {
		t.Fatal("a running Job whose mark is lost must be terminated, not double-run")
	}
}

// markBrokenStore breaks only MarkLaunched to exercise the double-execution
// guard (a running Job must be terminated instead of silently re-marked).
type markBrokenStore struct{ *fakeStore }

func (m *markBrokenStore) MarkLaunched(id uuid.UUID, podRef string) error {
	return errors.New("db write lost")
}

func TestReapTimedOut_DeletesOrphanAndRetries(t *testing.T) {
	stale := execJob(func(j *runmodels.DispatchJob) {
		j.ExecPodRef = "sdp-workflow/sdp-exec-orphan"
	})
	store := &fakeStore{stale: []runmodels.DispatchJob{stale}}
	driver := &fakeDriver{}
	e := testExecutor(store, driver, &fakeResolver{})

	if err := e.ReapTimedOut(context.Background()); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(driver.deleted) != 1 || !strings.Contains(driver.deleted[0], "sdp-exec-orphan") {
		t.Fatalf("orphan job must be terminated, deleted=%v", driver.deleted)
	}
	if len(store.failed) != 1 {
		t.Fatalf("reaped row must re-enter retry, failed=%v", store.failed)
	}
}

func TestReapTimedOut_GateBlocksStandby(t *testing.T) {
	store := &fakeStore{stale: []runmodels.DispatchJob{execJob(nil)}}
	driver := &fakeDriver{}
	e := testExecutor(store, driver, &fakeResolver{})
	e.SetSweepGate(func() bool { return false })

	if err := e.ReapTimedOut(context.Background()); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(driver.deleted) != 0 || len(store.failed) != 0 {
		t.Fatal("standby instance must not reap")
	}
}

type segmentStore struct {
	job *runmodels.DispatchJob
	won bool
}

func (s *segmentStore) GetByID(uuid.UUID) (*runmodels.DispatchJob, error) { return s.job, nil }

func (s *segmentStore) MarkCompletedIfActive(uuid.UUID) (int64, error) {
	if !s.won {
		return 0, nil
	}
	s.won = false
	return 1, nil
}

func TestCompleteSegment_OnlyWinnerCleansAndAdvances(t *testing.T) {
	job := execJob(func(j *runmodels.DispatchJob) { j.ExecPodRef = "ns/segment-job" })
	store := &segmentStore{job: &job, won: true}
	driver := &fakeDriver{}
	e := testExecutor(nil, driver, &fakeResolver{})

	won, err := e.CompleteSegment(context.Background(), store, job.ID)
	if err != nil || !won {
		t.Fatalf("first segment-done must win CAS: won=%v err=%v", won, err)
	}
	won, err = e.CompleteSegment(context.Background(), store, job.ID)
	if err != nil || won {
		t.Fatalf("duplicate segment-done must lose CAS: won=%v err=%v", won, err)
	}
	if len(driver.deleted) != 1 {
		t.Fatalf("base Job must be deleted exactly once, deleted=%v", driver.deleted)
	}
}

// hub#104: Concurrency must gate how many rows a round claims, measured
// against the cluster-wide in-flight count rather than process memory.

func TestRunExecutionRound_ClaimsOnlyUpToConcurrencyHeadroom(t *testing.T) {
	store := newFakeStore(execJob(nil), execJob(nil), execJob(nil), execJob(nil), execJob(nil))
	store.active = 3 // 3 already in flight elsewhere in the cluster
	driver := &fakeDriver{}
	e := NewExecutor(store, &fakeResolver{}, driver, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://x", Concurrency: 5, Batch: 25,
	})

	n, err := e.RunExecutionRound(context.Background())
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	if n != 2 {
		t.Fatalf("concurrency 5 with 3 active must launch exactly 2, got %d", n)
	}
	if len(driver.launched) != 2 {
		t.Fatalf("driver must have launched 2, got %v", driver.launched)
	}
}

func TestRunExecutionRound_AtCapacityLaunchesNothing(t *testing.T) {
	store := newFakeStore(execJob(nil), execJob(nil))
	store.active = 8
	driver := &fakeDriver{}
	e := NewExecutor(store, &fakeResolver{}, driver, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://x", Concurrency: 8, Batch: 25,
	})

	n, err := e.RunExecutionRound(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("at capacity must launch nothing: n=%d err=%v", n, err)
	}
	if len(driver.launched) != 0 {
		t.Fatalf("driver must not have launched, got %v", driver.launched)
	}
}

func TestRunExecutionRound_HeadroomCappedByBatch(t *testing.T) {
	rows := make([]runmodels.DispatchJob, 0, 30)
	for i := 0; i < 30; i++ {
		rows = append(rows, execJob(nil))
	}
	store := newFakeStore(rows...) // active == 0 → headroom == Concurrency
	driver := &fakeDriver{}
	e := NewExecutor(store, &fakeResolver{}, driver, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://x", Concurrency: 100, Batch: 10,
	})

	n, err := e.RunExecutionRound(context.Background())
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	if n != 10 {
		t.Fatalf("Batch must still cap a single round at 10, got %d", n)
	}
}

func TestRunExecutionRound_ReleaseFreesSlotForNextRound(t *testing.T) {
	// Round 1 fills the gate; a terminal frame then drops the in-flight
	// count (CompleteSegment flips the row to completed) and round 2 must
	// be able to claim the row that was left pending.
	store := newFakeStore(execJob(nil), execJob(nil))
	store.active = 0
	driver := &fakeDriver{}
	e := NewExecutor(store, &fakeResolver{}, driver, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://x", Concurrency: 1, Batch: 25,
	})

	n, _ := e.RunExecutionRound(context.Background())
	if n != 1 {
		t.Fatalf("round 1 with concurrency 1 must launch 1, got %d", n)
	}
	// Simulate the launched row now counting as in flight.
	store.active = 1
	store.pending = store.pending[1:]
	n, _ = e.RunExecutionRound(context.Background())
	if n != 0 {
		t.Fatalf("round 2 at capacity must launch 0, got %d", n)
	}
	// Terminal frame retires the row: in-flight back to 0.
	store.active = 0
	n, _ = e.RunExecutionRound(context.Background())
	if n != 1 {
		t.Fatalf("round 3 after release must launch the queued row, got %d", n)
	}
}
