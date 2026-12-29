package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// policyPipelineDefStore returns a pipeline with a fixed O-41 concurrency
// policy (fakePipelineDefStore always yields an empty policy = allow).
type policyPipelineDefStore struct{ policy string }

func (f policyPipelineDefStore) GetByID(uuid.UUID) (*pipelinemodels.Pipeline, error) {
	return &pipelinemodels.Pipeline{
		Name:              "p",
		Version:           1,
		ComponentID:       uuid.New(),
		ConcurrencyPolicy: f.policy,
	}, nil
}

// TestTriggerForbidRejectsSecondRun: with policy=forbid, a trigger while an
// active run exists is rejected with 409 before anything is persisted.
func TestTriggerForbidRejectsSecondRun(t *testing.T) {
	store := newFakeDispatchStore()
	runStore := newFakePipelineRunStore()
	svc := newFullTestService(store)
	svc.repo = runStore
	svc.pipelineRepo = policyPipelineDefStore{policy: pipelinemodels.ConcurrencyForbid}

	pid := uuid.New()
	req := &models.TriggerRequest{EnvironmentIDs: []uuid.UUID{uuid.New()}, TriggeredBy: "tester"}
	if _, err := svc.Trigger(pid, req); err != nil {
		t.Fatalf("first trigger under forbid must succeed: %v", err)
	}
	_, err := svc.Trigger(pid, req)
	var ae *common.APIError
	if !errors.As(err, &ae) || ae.Code != http.StatusConflict {
		t.Fatalf("second trigger under forbid must be 409, got %v", err)
	}
	if len(runStore.runs) != 1 {
		t.Fatalf("forbid must not persist the rejected run, got %d runs", len(runStore.runs))
	}
	// The pre-check's 409 is advisory: its count ran outside the trigger
	// transaction and may be stale, so the message must not quote a number.
	// The authoritative gate is CreateRunWithQuota's row-locked count.
	for _, r := range ae.Reasons {
		if strings.Contains(r, "active run(s)") {
			t.Fatalf("forbid 409 must not quote a stale active-run count, got %q", r)
		}
	}
}

// TestTriggerForbidFallbackPathRejectsSecondRun: the non-transactional store
// fallback (unit-test fakes) must still enforce forbid — the pre-check is the
// only gate on that path, so losing it would let a second run through.
func TestTriggerForbidFallbackPathRejectsSecondRun(t *testing.T) {
	store := newFakeDispatchStore()
	runStore := newFakePipelineRunStore()
	svc := newFullTestService(store)
	svc.repo = runStore
	svc.pipelineRepo = policyPipelineDefStore{policy: pipelinemodels.ConcurrencyForbid}

	pid := uuid.New()
	req := &models.TriggerRequest{EnvironmentIDs: []uuid.UUID{uuid.New()}, TriggeredBy: "tester"}
	if _, err := svc.Trigger(pid, req); err != nil {
		t.Fatalf("first trigger under forbid must succeed: %v", err)
	}
	_, err := svc.Trigger(pid, req)
	var ae *common.APIError
	if !errors.As(err, &ae) || ae.Code != http.StatusConflict {
		t.Fatalf("second trigger under forbid must be 409, got %v", err)
	}
}

// TestTriggerQueueParksAndPromotes: with policy=queue and limit N=1, the
// second trigger parks as PendingQueue with a held dispatch job; once the
// first run reaches a terminal phase, SweepQueued promotes the queued run
// back to Pending and releases the job for delivery.
func TestTriggerQueueParksAndPromotes(t *testing.T) {
	store := newFakeDispatchStore()
	runStore := newFakePipelineRunStore()
	svc := newFullTestService(store)
	svc.repo = runStore
	svc.pipelineRepo = policyPipelineDefStore{policy: pipelinemodels.ConcurrencyQueue}
	svc.runConcurrencyLimit = 1

	pid := uuid.New()
	req := &models.TriggerRequest{EnvironmentIDs: []uuid.UUID{uuid.New()}, TriggeredBy: "tester"}
	first, err := svc.Trigger(pid, req)
	if err != nil {
		t.Fatalf("first trigger: %v", err)
	}
	if first[0].Phase != runnerapi.PipelineRunPending {
		t.Fatalf("first run must be Pending, got %s", first[0].Phase)
	}
	second, err := svc.Trigger(pid, req)
	if err != nil {
		t.Fatalf("second trigger under queue must succeed (park): %v", err)
	}
	if second[0].Phase != models.PipelineRunPendingQueue {
		t.Fatalf("second run must park as PendingQueue, got %s", second[0].Phase)
	}
	var held *models.DispatchJob
	for _, j := range store.all() {
		if j.PipelineRunID == second[0].ID {
			cp := j
			held = &cp
		}
	}
	if held == nil || held.State != models.DispatchJobHeld {
		t.Fatalf("queued run's dispatch job must be held, got %+v", held)
	}

	// First run finishes → capacity frees → sweep promotes the queued run.
	done := *first[0]
	done.Phase = runnerapi.PipelineRunFailed
	if err := runStore.Update(&done); err != nil {
		t.Fatalf("mark first run failed: %v", err)
	}
	if err := svc.SweepQueued(context.Background()); err != nil {
		t.Fatalf("SweepQueued: %v", err)
	}
	got, err := runStore.GetByID(second[0].ID)
	if err != nil {
		t.Fatalf("reload queued run: %v", err)
	}
	if got.Phase != runnerapi.PipelineRunPending {
		t.Fatalf("queued run must be promoted to Pending, got %s", got.Phase)
	}
	released, _ := store.ReleaseHeld(got.ID) // zero rows = already released by the sweep
	if released != 0 {
		t.Fatalf("sweep must release the held job itself, still held after sweep")
	}
}

// TestSweepRunTimeoutsFailsAgedRun: only non-terminal runs whose
// COALESCE(start_time, created_at)+effective_timeout has passed are failed
// with reason PipelineRunTimeout. Fresh runs are untouched, and a run with
// timeout_seconds = 0 is bounded by the service default (hub#105), never
// left to run forever.
func TestSweepRunTimeoutsFailsAgedRun(t *testing.T) {
	runStore := newFakePipelineRunStore()
	svc := &PipelineRunService{repo: runStore, runDefaultTimeout: time.Hour}

	now := time.Now()
	aged := &models.PipelineRun{Phase: runnerapi.PipelineRunRunning, TimeoutSeconds: 60, StartTime: timePtr(now.Add(-2 * time.Hour))}
	fresh := &models.PipelineRun{Phase: runnerapi.PipelineRunRunning, TimeoutSeconds: 3600, StartTime: timePtr(now)}
	zeroAged := &models.PipelineRun{Phase: runnerapi.PipelineRunRunning, TimeoutSeconds: 0, StartTime: timePtr(now.Add(-2 * time.Hour))}
	zeroFresh := &models.PipelineRun{Phase: runnerapi.PipelineRunRunning, TimeoutSeconds: 0, StartTime: timePtr(now)}
	for _, r := range []*models.PipelineRun{aged, fresh, zeroAged, zeroFresh} {
		if err := runStore.Create(r); err != nil {
			t.Fatalf("seed run: %v", err)
		}
	}
	n, err := svc.SweepRunTimeouts(context.Background(), now)
	if err != nil {
		t.Fatalf("SweepRunTimeouts: %v", err)
	}
	if n != 2 {
		t.Fatalf("aged run and zero-timeout aged run must both be failed, got %d", n)
	}
	for _, id := range []uuid.UUID{aged.ID, zeroAged.ID} {
		got, _ := runStore.GetByID(id)
		if got.Phase != runnerapi.PipelineRunFailed || got.Message != "PipelineRunTimeout" {
			t.Fatalf("run %s must fail with PipelineRunTimeout, got %s/%s", id, got.Phase, got.Message)
		}
		if got.CompletionTime == nil {
			t.Fatalf("timed-out run %s must get a completion time", id)
		}
	}
	for _, id := range []uuid.UUID{fresh.ID, zeroFresh.ID} {
		r, _ := runStore.GetByID(id)
		if r.Phase != runnerapi.PipelineRunRunning {
			t.Fatalf("run %s must stay Running, got %s", id, r.Phase)
		}
	}
}

// TestSweepRunTimeoutsDefaultFallsBackToConst: a service built without an
// explicit runDefaultTimeout (zero value) still bounds timeout_seconds = 0
// runs with DefaultRunTimeout rather than skipping them.
func TestSweepRunTimeoutsDefaultFallsBackToConst(t *testing.T) {
	runStore := newFakePipelineRunStore()
	svc := &PipelineRunService{repo: runStore}

	now := time.Now()
	zeroAged := &models.PipelineRun{Phase: runnerapi.PipelineRunRunning, TimeoutSeconds: 0, StartTime: timePtr(now.Add(-DefaultRunTimeout - time.Minute))}
	if err := runStore.Create(zeroAged); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	n, err := svc.SweepRunTimeouts(context.Background(), now)
	if err != nil {
		t.Fatalf("SweepRunTimeouts: %v", err)
	}
	if n != 1 {
		t.Fatalf("zero-timeout run older than DefaultRunTimeout must be failed, got %d", n)
	}
}

// TestSweepRunTimeoutsTerminalUntouched: a run already in a terminal phase is
// never rewritten by the reaper even if its effective timeout has elapsed.
func TestSweepRunTimeoutsTerminalUntouched(t *testing.T) {
	runStore := newFakePipelineRunStore()
	svc := &PipelineRunService{repo: runStore, runDefaultTimeout: time.Hour}

	now := time.Now()
	done := &models.PipelineRun{Phase: runnerapi.PipelineRunSucceeded, TimeoutSeconds: 0, StartTime: timePtr(now.Add(-3 * time.Hour))}
	if err := runStore.Create(done); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	n, err := svc.SweepRunTimeouts(context.Background(), now)
	if err != nil {
		t.Fatalf("SweepRunTimeouts: %v", err)
	}
	if n != 0 {
		t.Fatalf("terminal run must not be swept, got %d", n)
	}
}
