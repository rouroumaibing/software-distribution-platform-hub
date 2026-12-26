package executor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// lockedStore wraps fakeStore so the Run loop can be driven from a
// goroutine under -race. The unlocked fakeStore stays as-is for the
// synchronous tests above.
type lockedStore struct {
	mu   sync.Mutex
	base *fakeStore
}

func (l *lockedStore) CountActiveExec() (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.CountActiveExec()
}

func (l *lockedStore) ListPendingExec(limit int) ([]runmodels.DispatchJob, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.ListPendingExec(limit)
}
func (l *lockedStore) MarkDispatching(id uuid.UUID) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.MarkDispatching(id)
}
func (l *lockedStore) MarkLaunched(id uuid.UUID, podRef string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.MarkLaunched(id, podRef)
}
func (l *lockedStore) MarkFailed(id uuid.UUID, lastErr string, nextRetryAt time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.MarkFailed(id, lastErr, nextRetryAt)
}
func (l *lockedStore) MarkDead(id uuid.UUID, lastErr string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.MarkDead(id, lastErr)
}
func (l *lockedStore) ListStaleDispatching(cutoff time.Time) ([]runmodels.DispatchJob, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.ListStaleDispatching(cutoff)
}

func (l *lockedStore) ListStaleDispatched(cutoff time.Time) ([]runmodels.DispatchJob, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.ListStaleDispatched(cutoff)
}

func (l *lockedStore) TouchDispatched(ctx context.Context, id uuid.UUID) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.base.TouchDispatched(ctx, id)
}
func (l *lockedStore) launchedCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.base.launched)
}

type lockedDriver struct {
	mu       sync.Mutex
	launched []string
}

func (d *lockedDriver) Launch(ctx context.Context, job ExecutableJob) (PodRef, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.launched = append(d.launched, job.JobID.String())
	return PodRef{Namespace: "sdp-workflow", Name: "job-" + job.JobID.String()[:8]}, nil
}

func (d *lockedDriver) Terminate(ctx context.Context, ref PodRef) error { return nil }

func (d *lockedDriver) Exists(ctx context.Context, ref PodRef) (bool, error) { return true, nil }

func (d *lockedDriver) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.launched)
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func newWakeExecutor(store DispatchStore) (*Executor, *lockedDriver) {
	drv := &lockedDriver{}
	e := NewExecutor(store, &fakeResolver{}, drv, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://www.sdpworkflow.com",
		Tick: time.Hour, // long enough that only a wake can trigger a round
	})
	return e, drv
}

// TestWake_NeverBlocks coalesces: two pokes while the loop is idle leave one
// signal queued and the second call returns immediately.
func TestWake_NeverBlocks(t *testing.T) {
	e, _ := newWakeExecutor(newFakeStore())
	done := make(chan struct{})
	go func() {
		e.Wake()
		e.Wake()
		e.Wake()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Wake blocked")
	}
	if got := len(e.wake); got != 1 {
		t.Fatalf("wake channel should hold exactly one coalesced signal, got %d", got)
	}
}

// TestRun_WakeClaimsImmediately: a pending row added after start is claimed
// within a few ms of Wake, far below the Tick.
func TestRun_WakeClaimsImmediately(t *testing.T) {
	base := newFakeStore()
	store := &lockedStore{base: base}
	e, drv := newWakeExecutor(store)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)

	store.mu.Lock()
	base.pending = append(base.pending, execJob(nil))
	store.mu.Unlock()
	start := time.Now()
	e.Wake()

	if !waitFor(t, func() bool { return drv.count() == 1 }) {
		t.Fatal("wake did not produce a launch within 2s")
	}
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Fatalf("wake path took %v; want well under the %v tick", el, e.cfg.Tick)
	}
}

// TestRun_WakeOnStandbyIsNoop: a gated (standby) executor ignores wakes.
func TestRun_WakeOnStandbyIsNoop(t *testing.T) {
	store := &lockedStore{base: newFakeStore(execJob(nil))}
	e, drv := newWakeExecutor(store)
	e.SetSweepGate(func() bool { return false })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)
	e.Wake()
	time.Sleep(50 * time.Millisecond)

	if n := drv.count(); n != 0 {
		t.Fatalf("standby executor launched %d jobs on wake; want 0", n)
	}
}

// TestRun_TickerFallbackClaimsOrphans: a row nobody signaled (restart orphan)
// is still claimed by the ticker.
func TestRun_TickerFallbackClaimsOrphans(t *testing.T) {
	store := &lockedStore{base: newFakeStore(execJob(nil))}
	drv := &lockedDriver{}
	e := NewExecutor(store, &fakeResolver{}, drv, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://www.sdpworkflow.com",
		Tick: 20 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)

	if !waitFor(t, func() bool { return drv.count() == 1 }) {
		t.Fatal("ticker fallback did not claim the orphan row within 2s")
	}
}

// TestRun_WakeAndTickCollapseToOneLaunch: a wake racing the tick must not
// double-launch the same row (CAS collapses contention; the fake CAS also
// only wins once per row because the row is removed from pending on claim).
func TestRun_WakeAndTickCollapseToOneLaunch(t *testing.T) {
	base := newFakeStore(execJob(nil))
	// Drop the row on claim so a second round finds nothing.
	base.onClaim = func() { base.pending = nil }
	store := &lockedStore{base: base}
	drv := &lockedDriver{}
	e := NewExecutor(store, &fakeResolver{}, drv, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://www.sdpworkflow.com",
		Tick: 10 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)
	for i := 0; i < 20; i++ {
		e.Wake()
	}
	time.Sleep(100 * time.Millisecond)

	if n := drv.count(); n != 1 {
		t.Fatalf("row launched %d times across wake+tick; want exactly 1", n)
	}
}

// lateRowStore returns a row only from the second ListPendingExec call on: the
// first round's SELECT misses it because the enqueue path had not committed it
// yet (the window wakeOverflow exists to close).
type lateRowStore struct {
	lockedStore
	calls   atomic.Int32
	claimed atomic.Bool
	late    runmodels.DispatchJob
}

func (s *lateRowStore) ListPendingExec(limit int) ([]runmodels.DispatchJob, error) {
	if s.calls.Add(1) < 2 {
		return nil, nil
	}
	return []runmodels.DispatchJob{s.late}, nil
}

// MarkDispatching claims only the late row (the base fakeStore knows nothing
// about it and would lose the CAS); a second claim on it loses, as in prod.
func (s *lateRowStore) MarkDispatching(id uuid.UUID) (int64, error) {
	if id != s.late.ID || s.claimed.Swap(true) {
		return 0, nil
	}
	return 1, nil
}

// TestRun_RearmsAfterCoalescedWakePicksUpLateRow: a Wake() that lands while
// another is queued is dropped, on the assumption the round it interrupts
// drains everything. When the row behind the dropped signal commits after
// that round's SELECT, only a re-armed round can claim it before the ticker.
func TestRun_RearmsAfterCoalescedWakePicksUpLateRow(t *testing.T) {
	late := runmodels.DispatchJob{ID: uuid.New(), State: runmodels.DispatchJobPending}
	// base is primed before Run starts so MarkDispatching on the late row
	// resolves; nothing mutates the store after the loop is running.
	store := &lateRowStore{late: late, lockedStore: lockedStore{base: newFakeStore()}}
	e, drv := newWakeExecutor(store)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)

	// Two pokes back-to-back: the second is coalesced and sets overflow.
	e.Wake()
	e.Wake()

	// Round 1 sees nothing (late row not yet "committed"), then re-arms;
	// round 2 lists the late row and launches it.
	if !waitFor(t, func() bool { return drv.count() == 1 }) {
		t.Fatalf("late row must be claimed by the re-armed round, launches=%d calls=%d", drv.count(), store.calls.Load())
	}
}

// TestRun_NoRearmWithoutOverflow: a single Wake() must not spin extra rounds
// once the queue is drained — the ticker stays the only fallback.
func TestRun_NoRearmWithoutOverflow(t *testing.T) {
	store := &lockedStore{base: newFakeStore()}
	e, _ := newWakeExecutor(store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)
	e.Wake()
	// give the loop ample time to (wrongly) spin if it re-armed unconditionally
	time.Sleep(50 * time.Millisecond)
	if e.wakeOverflow.Load() {
		t.Fatalf("overflow must not be set by a single wake")
	}
}
