package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/gateway"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// offlineDispatcher fails every Dispatch with the real gateway.ErrNoRunner,
// mirroring what the WS dispatcher returns for a target without a live
// connection. Approve/RolloutControl/RerunTask/Cancel succeed (not under test).
type offlineDispatcher struct {
	mu         sync.Mutex
	fail       bool
	dispatched []uuid.UUID
	localConns map[uuid.UUID]bool // nil = no target has a local connection
}

func (d *offlineDispatcher) HasLocalConn(targetID uuid.UUID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.localConns[targetID]
}

func (d *offlineDispatcher) Dispatch(_ context.Context, targetID uuid.UUID, _ *runnerapi.ApplyPipelineRunPayload) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return gateway.ErrNoRunner
	}
	d.dispatched = append(d.dispatched, targetID)
	return nil
}

func (d *offlineDispatcher) Approve(context.Context, uuid.UUID, *runnerapi.ApproveTaskPayload) error {
	return nil
}

func (d *offlineDispatcher) RolloutControl(context.Context, uuid.UUID, *runnerapi.RolloutControlPayload) error {
	return nil
}

func (d *offlineDispatcher) RerunTask(context.Context, uuid.UUID, *runnerapi.RerunTaskPayload) error {
	return nil
}

func (d *offlineDispatcher) CancelPipelineRun(context.Context, uuid.UUID, *runnerapi.CancelPipelineRunPayload) error {
	return nil
}

func (d *offlineDispatcher) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.dispatched)
}

// TestOfflineDispatchReleasesJobPending: when Dispatch fails with
// ErrNoRunner, the job is released back to pending (not failed with a
// backoff), so it is neither swept (pending jobs are not swept) nor aged
// toward dead — the reconnect drain is its delivery path (ADR-002 decision A).
func TestOfflineDispatchReleasesJobPending(t *testing.T) {
	store := newFakeDispatchStore()
	disp := &offlineDispatcher{fail: true}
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

	if err := svc.tryDeliver(context.Background(), jobID); !errors.Is(err, gateway.ErrNoRunner) {
		t.Fatalf("tryDeliver should surface ErrNoRunner, got %v", err)
	}

	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobPending {
		t.Fatalf("offline job must be released back to pending, got %s", j.State)
	}
	if j.NextRetryAt != nil {
		t.Fatalf("pending job must not carry a backoff deadline, got %v", j.NextRetryAt)
	}
	// A2 (invariants audit, docs shared/invariants.md §A): an offline round is
	// "no route right now" (ADR-002 decision A), not a genuine delivery
	// failure, so the CAS increment is rolled back on release — the budget
	// must read 0 after an offline cycle, never aging the job toward dead.
	if j.Attempts != 0 {
		t.Fatalf("offline round must leave the retry budget untouched, got %d", j.Attempts)
	}
}

// TestOfflineNeverDies: arbitrarily many offline cycles must never retire the
// job as dead — the retry budget only counts genuine delivery failures. After
// the target comes back, a single drain delivers the job.
func TestOfflineNeverDies(t *testing.T) {
	store := newFakeDispatchStore()
	disp := &offlineDispatcher{fail: true}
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

	for i := 0; i < 5*MaxDispatchAttempts; i++ {
		if err := svc.tryDeliver(context.Background(), jobID); !errors.Is(err, gateway.ErrNoRunner) {
			t.Fatalf("attempt %d: want ErrNoRunner, got %v", i, err)
		}
	}
	j := store.mustGet(t, jobID)
	if j.State == models.DispatchJobDead {
		t.Fatalf("offline cycles must never dead the job (attempts=%d)", j.Attempts)
	}

	// Target comes online: the reconnect drain delivers exactly once.
	disp.fail = false
	if err := svc.DrainTarget(context.Background(), targetID); err != nil {
		t.Fatalf("drain: %v", err)
	}
	j = store.mustGet(t, jobID)
	if j.State != models.DispatchJobDispatched {
		t.Fatalf("job should be dispatched after reconnect, got %s", j.State)
	}
	if disp.count() != 1 {
		t.Fatalf("dispatcher should have succeeded exactly once, got %d", disp.count())
	}
}

// TestOfflineThenGenuineFailureStillDead: a genuine (non-offline) delivery
// failure still consumes the retry budget and retires the job as dead after
// MaxDispatchAttempts — the offline release must not have weakened that path.
type genuineFailDispatcher struct{ offlineDispatcher }

func (d *genuineFailDispatcher) Dispatch(_ context.Context, _ uuid.UUID, _ *runnerapi.ApplyPipelineRunPayload) error {
	return errors.New("ws write failed")
}

func TestOfflineThenGenuineFailureStillDead(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newTestService(&genuineFailDispatcher{}, store)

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

	for i := 0; i < MaxDispatchAttempts; i++ {
		if err := svc.tryDeliver(context.Background(), jobID); err == nil {
			t.Fatalf("attempt %d: want error, got nil", i)
		}
	}
	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobDead {
		t.Fatalf("genuine failures must dead the job after %d attempts, got %s", MaxDispatchAttempts, j.State)
	}
}

// TestDispatchBackoffValues: backoff grows 5s→10s→…, capped at 2m.
func TestDispatchBackoffValues(t *testing.T) {
	cases := []struct {
		attempts int
		want     int64 // seconds
	}{
		{1, 5}, {2, 10}, {3, 20}, {4, 40}, {5, 80},
		{6, 120}, {7, 120}, {20, 120}, // cap from attempt 6 on
	}
	for _, c := range cases {
		if got := dispatchBackoff(c.attempts); int64(got.Seconds()) != c.want {
			t.Fatalf("dispatchBackoff(%d) = %v, want %ds", c.attempts, got, c.want)
		}
	}
}
