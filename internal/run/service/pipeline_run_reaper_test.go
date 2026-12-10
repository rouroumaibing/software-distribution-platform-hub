package service

// file pipeline_run_reaper_test.go: lost-delivery reaper (sweepOnce → reapLost)
// and retry-budget semantics. The post-CAS states (dispatching/dispatched) are
// re-examined by nobody else; the reaper returns rounds whose outcome was never
// confirmed to the failed→retry cycle. Runner-side apply is idempotent, so
// redelivery is safe (invariants.md §A3).

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
)

// reaperService builds a service with both stores wired (sweepOnce needs the
// run store to correlate stale dispatched jobs with run phases).
func reaperService(disp Dispatcher, store *fakeDispatchStore, runs *fakePipelineRunStore) *PipelineRunService {
	return &PipelineRunService{
		dispatcher:          disp,
		dispatchRepo:        store,
		repo:                runs,
		sweepInterval:       20 * time.Millisecond,
		deliveryLostTimeout: 50 * time.Millisecond,
	}
}

// TestReaperReclaimsStaleDispatching: a job stuck in dispatching past the
// timeout (hub died between CAS win and the terminal mark) goes back to
// failed and re-enters the retry cycle. The consumed attempt stays consumed:
// the outcome was never confirmed.
func TestReaperReclaimsStaleDispatching(t *testing.T) {
	store := newFakeDispatchStore()
	svc := reaperService(&offlineDispatcher{localConns: map[uuid.UUID]bool{}}, store, newFakePipelineRunStore())

	runID := uuid.New()
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      uuid.New(),
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobDispatching,
		Attempts:      3,
		UpdatedAt:     time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	jobID := store.all()[0].ID

	// Fresh job (updated just now) must be spared by the same pass.
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: uuid.New(),
		TargetID:      uuid.New(),
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobDispatching,
		UpdatedAt:     time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	freshID := store.all()[1].ID

	svc.sweepOnce(context.Background())

	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobFailed {
		t.Fatalf("stale dispatching job must be reaped to failed, state=%s", j.State)
	}
	if j.NextRetryAt == nil {
		t.Fatal("reaped job must carry a retry deadline")
	}
	if j.Attempts != 3 {
		t.Fatalf("reaping must not further mutate attempts, got %d", j.Attempts)
	}
	if fresh := store.mustGet(t, freshID); fresh.State != models.DispatchJobDispatching {
		t.Fatalf("fresh dispatching job must be untouched, state=%s", fresh.State)
	}
}

// TestReaperRequeuesStaleDispatchedPendingRun: dispatched + run still in its
// pre-apply phase = handoff provably never landed → requeue for redelivery.
func TestReaperRequeuesStaleDispatchedPendingRun(t *testing.T) {
	store := newFakeDispatchStore()
	runs := newFakePipelineRunStore()
	// fail=true: the retry after reaping hits ErrNoRunner, so the end state is
	// deterministic (failed, awaiting the next due retry) instead of racing
	// through a successful redelivery.
	svc := reaperService(&offlineDispatcher{fail: true, localConns: map[uuid.UUID]bool{}}, store, runs)

	runID := uuid.New()
	if err := runs.Create(&models.PipelineRun{ID: runID, Phase: runnerapi.PipelineRunPending}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      uuid.New(),
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobDispatched,
		UpdatedAt:     time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	jobID := store.all()[0].ID

	svc.sweepOnce(context.Background())

	// End state after one sweep pass: reaped to failed, immediately retried
	// by the same sweep (offline dispatcher → ErrNoRunner → pending). Either
	// way the dispatched handoff must not survive the pass.
	j := store.mustGet(t, jobID)
	if j.State != models.DispatchJobFailed && j.State != models.DispatchJobPending {
		t.Fatalf("stale dispatched job with pre-apply run must be requeued, state=%s", j.State)
	}
}

// TestReaperSparesProgressedDispatched: the runner demonstrably applied the
// payload (run left the pre-apply phase) — the dispatched job is terminal
// success and must be left alone.
func TestReaperSparesProgressedDispatched(t *testing.T) {
	store := newFakeDispatchStore()
	runs := newFakePipelineRunStore()
	svc := reaperService(&offlineDispatcher{localConns: map[uuid.UUID]bool{}}, store, runs)

	runID := uuid.New()
	if err := runs.Create(&models.PipelineRun{ID: runID, Phase: runnerapi.PipelineRunRunning}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(&models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      uuid.New(),
		Payload:       mustMarshal(t, samplePayload()),
		State:         models.DispatchJobDispatched,
		UpdatedAt:     time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	svc.sweepOnce(context.Background())

	if j := store.mustGet(t, store.all()[0].ID); j.State != models.DispatchJobDispatched {
		t.Fatalf("progressed dispatched job must stay dispatched, state=%s", j.State)
	}
}

// TestNotifyRoundsNeverConsumeBudget: the notify path (post §2.6 switch)
// writes no dispatch-job state at all — pending stays pending with zero
// budget consumed across arbitrarily many rounds, including rounds where the
// signal itself errors mid-write. Only the claim path mutates the job.
func TestNotifyRoundsNeverConsumeBudget(t *testing.T) {
	store := newFakeDispatchStore()
	targetID := uuid.New()
	disp := &offlineDispatcher{fail: true, localConns: map[uuid.UUID]bool{targetID: true}}
	svc := reaperService(disp, store, newFakePipelineRunStore())

	jobID := pendingJob(t, store, uuid.New(), targetID)

	for i := 0; i < 3; i++ {
		if err := svc.tryDeliver(context.Background(), jobID); err != nil {
			t.Fatalf("round %d: notify must never error, got %v", i, err)
		}
		j := store.mustGet(t, jobID)
		if j.State != models.DispatchJobPending {
			t.Fatalf("round %d: job must stay pending, state=%s", i, j.State)
		}
		if j.Attempts != 0 {
			t.Fatalf("round %d: notify round must not consume budget, attempts=%d", i, j.Attempts)
		}
	}
}
