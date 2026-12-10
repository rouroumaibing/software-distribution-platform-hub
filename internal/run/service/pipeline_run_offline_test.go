package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// offlineDispatcher simulates a target whose WebSocket connection is NOT held
// by this replica: HasLocalConn returns false, so notifyPending skips the
// signal entirely (claim poller recovers). With conns set it records the
// notify and returns a configurable error (lost frames are swallowed by
// design — the signal is best-effort).
type offlineDispatcher struct {
	mu         sync.Mutex
	fail       bool
	notified   []uuid.UUID
	localConns map[uuid.UUID]bool // nil = no target has a local connection
}

func (d *offlineDispatcher) HasLocalConn(targetID uuid.UUID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.localConns[targetID]
}

func (d *offlineDispatcher) NotifyJobs(_ context.Context, targetID uuid.UUID) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return errors.New("frame lost")
	}
	d.notified = append(d.notified, targetID)
	return nil
}

func (d *offlineDispatcher) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.notified)
}

// TestNotifyNeverMutatesJob: the notify path writes no dispatch-job state —
// no occupancy, no attempts, no backoff, no dead letter. Arbitrarily many
// notify rounds on an offline target leave the job exactly as it was; the
// job stays pending until the Runner claims it over HTTP (§2.6 target state).
func TestNotifyNeverMutatesJob(t *testing.T) {
	store := newFakeDispatchStore()
	disp := &offlineDispatcher{} // no local conns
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
		if err := svc.tryDeliver(context.Background(), jobID); err != nil {
			t.Fatalf("attempt %d: notify path must never error, got %v", i, err)
		}
	}
	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobPending {
		t.Fatalf("job must stay pending through offline cycles, got %s", j.State)
	}
	if j.NextRetryAt != nil {
		t.Fatalf("pending job must not carry a backoff deadline, got %v", j.NextRetryAt)
	}
	if j.Attempts != 0 {
		t.Fatalf("notify rounds must leave the retry budget untouched, got %d", j.Attempts)
	}
	if disp.count() != 0 {
		t.Fatalf("no signal may be emitted without a local connection, got %d", disp.count())
	}
}

// TestNotifySignalFailureStillPending: even a lost frame (NotifyJobs returns
// an error mid-write) is harmless — the job stays pending with zero budget
// consumed, and the claim poller bounds the recovery delay.
func TestNotifySignalFailureStillPending(t *testing.T) {
	store := newFakeDispatchStore()
	targetID := uuid.New()
	disp := &offlineDispatcher{fail: true, localConns: map[uuid.UUID]bool{targetID: true}}
	svc := newTestService(disp, store)

	runID := uuid.New()
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobPending,
	}); err != nil {
		t.Fatal(err)
	}
	jobID := store.all()[0].ID

	for i := 0; i < 3; i++ {
		if err := svc.tryDeliver(context.Background(), jobID); err != nil {
			t.Fatalf("attempt %d: lost frame must be swallowed, got %v", i, err)
		}
	}
	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobPending {
		t.Fatalf("job must stay pending after lost frames, got %s", j.State)
	}
	if j.Attempts != 0 {
		t.Fatalf("lost frames must not consume the retry budget, got %d", j.Attempts)
	}
}

// TestNotifyOnReconnectSignalsOnce: after the target comes online, a single
// drain emits exactly one signal; the job itself stays pending (the claim
// path owns the dispatched terminal state).
func TestNotifyOnReconnectSignalsOnce(t *testing.T) {
	store := newFakeDispatchStore()
	targetID := uuid.New()
	disp := &offlineDispatcher{}
	svc := newTestService(disp, store)

	runID := uuid.New()
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobPending,
	}); err != nil {
		t.Fatal(err)
	}
	jobID := store.all()[0].ID

	// Target comes online: the reconnect drain signals exactly once.
	disp.mu.Lock()
	disp.localConns = map[uuid.UUID]bool{targetID: true}
	disp.mu.Unlock()
	if err := svc.DrainTarget(context.Background(), targetID); err != nil {
		t.Fatalf("drain: %v", err)
	}
	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobPending {
		t.Fatalf("job stays pending after notify (claim owns terminal state), got %s", j.State)
	}
	if disp.count() != 1 {
		t.Fatalf("dispatcher should have signalled exactly once, got %d", disp.count())
	}
}

// TestDispatchBackoffValues: backoff grows 5s→10s→…, capped at 2m. The reaper
// still routes lost rounds (stale dispatching/dispatched) through this cycle.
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
