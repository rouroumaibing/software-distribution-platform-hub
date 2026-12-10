package service

// file pipeline_run_pending_delivery_test.go: cross-pod pending delivery pump
// (RunPendingDelivery). The gateway connection registry is per-pod state, so
// when a trigger lands on a replica without the target's connection the job
// waits in pending state; the connection-owning replica's pump delivers it.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

func pendingJob(t *testing.T, store *fakeDispatchStore, runID, targetID uuid.UUID) uuid.UUID {
	t.Helper()
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobPending,
	}); err != nil {
		t.Fatal(err)
	}
	return store.all()[len(store.all())-1].ID
}

// TestPendingDeliveryPumpSignalsLocalConn: the replica holding the target's
// connection emits the "work is waiting" signal for the pending job within
// one pump tick. The job itself stays pending — the claim path owns the
// dispatched terminal state (§2.6 notify/claim switch).
func TestPendingDeliveryPumpSignalsLocalConn(t *testing.T) {
	store := newFakeDispatchStore()
	targetID := uuid.New()
	disp := &offlineDispatcher{localConns: map[uuid.UUID]bool{targetID: true}}
	svc := newTestService(disp, store)

	jobID := pendingJob(t, store, uuid.New(), targetID)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.RunPendingDelivery(ctx, 10*time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for {
		if disp.count() == 1 {
			j := store.mustGet(t, jobID)
			if j.State != models.DispatchJobPending {
				t.Fatalf("pump signal must not mutate the job (claim owns terminal state), state=%s", j.State)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending job not signalled by connection-owning replica, notifies=%d", disp.count())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestPendingDeliveryPumpSkipsForeignConn: a replica without the target's
// connection must not attempt delivery (no dispatcher call, no DB writes —
// the job stays pending for the connection-owning replica).
func TestPendingDeliveryPumpSkipsForeignConn(t *testing.T) {
	store := newFakeDispatchStore()
	disp := &offlineDispatcher{localConns: map[uuid.UUID]bool{}} // no conns at all
	svc := newTestService(disp, store)

	jobID := pendingJob(t, store, uuid.New(), uuid.New())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		svc.RunPendingDelivery(ctx, 10*time.Millisecond)
		close(done)
	}()

	deadline := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(deadline) {
		j := store.mustGet(t, jobID)
		if j.State != models.DispatchJobPending || j.Attempts != 0 {
			t.Fatalf("foreign-conn replica must leave pending jobs untouched, state=%s attempts=%d", j.State, j.Attempts)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if disp.count() != 0 {
		t.Fatalf("dispatcher must not be called without a local connection, calls=%d", disp.count())
	}
	cancel()
	<-done
}

// TestPendingDeliveryIgnoresHeldJobs: O-41 queued runs park their first
// dispatch job in held state; the pump (like SweepPending/DrainTarget) must
// not deliver them before promotion.
func TestPendingDeliveryIgnoresHeldJobs(t *testing.T) {
	store := newFakeDispatchStore()
	disp := &offlineDispatcher{localConns: map[uuid.UUID]bool{}}
	svc := newTestService(disp, store)

	targetID := uuid.New()
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: uuid.New(),
		TargetID:      targetID,
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobHeld,
	}); err != nil {
		t.Fatal(err)
	}
	disp.mu.Lock()
	disp.localConns[targetID] = true
	disp.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.RunPendingDelivery(ctx, 10*time.Millisecond)

	jobID := store.all()[0].ID
	deadline := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(deadline) {
		if j := store.mustGet(t, jobID); j.State != models.DispatchJobHeld {
			t.Fatalf("held job must not be delivered by the pump, state=%s", j.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if disp.count() != 0 {
		t.Fatalf("held job must never reach the dispatcher, calls=%d", disp.count())
	}
}
