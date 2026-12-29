package service

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"
)

// asCoded unwraps err until it finds a *common.APIError and returns its HTTP code.
func asCoded(err error) (int, bool) {
	type unwrapper interface{ Unwrap() error }
	for e := err; e != nil; {
		if c, ok := e.(*common.APIError); ok {
			return c.Code, true
		}
		u, ok := e.(unwrapper)
		if !ok {
			return 0, false
		}
		e = u.Unwrap()
	}
	return 0, false
}

// Cancelling a PendingQueue run must retire the run's held dispatch job.
// The held row is keyed by pipeline_run_id; looking it up by the run id on
// dispatch_jobs.id hits zero rows and strands the held row forever.
func TestCancelRun_Queued_RetiresHeldJob(t *testing.T) {
	run := &models.PipelineRun{
		ID:            uuid.New(),
		EnvironmentID: uuid.New(),
		CRName:        "pr-q",
		CRNamespace:   "sdp-runs",
		Phase:         models.PipelineRunPendingQueue,
	}
	svc, _ := controlServiceCAS(run)
	store := svc.dispatchRepo.(*fakeDispatchStore)
	held := &models.DispatchJob{
		ID:            uuid.New(), // deliberately != run.ID
		PipelineRunID: run.ID,
		EnvironmentID: run.EnvironmentID,
		Kind:          models.DispatchKindApply,
		ExecKind:      models.ExecKindKubernetes,
		State:         models.DispatchJobHeld,
	}
	if err := store.Create(held); err != nil {
		t.Fatal(err)
	}

	if err := svc.CancelRun(context.Background(), run.ID, "alice"); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	row, _ := svc.repo.GetByID(run.ID)
	if row.Phase != runnerapi.PipelineRunCancelled {
		t.Fatalf("run phase = %s, want Cancelled", row.Phase)
	}
	store.mu.Lock()
	got := store.jobs[held.ID].State
	store.mu.Unlock()
	if got != models.DispatchJobDead {
		t.Fatalf("held dispatch job state = %s, want Dead", got)
	}
}

// A cancel that loses the CAS to a concurrent terminal transition must
// surface the lost race, not report success for a run that is not Cancelled.
func TestCancelRun_LostRace_ReturnsConflict(t *testing.T) {
	run := &models.PipelineRun{
		ID:            uuid.New(),
		EnvironmentID: uuid.New(),
		CRName:        "pr-race",
		CRNamespace:   "sdp-runs",
		Phase:         runnerapi.PipelineRunRunning,
	}
	svc, rs := controlServiceCAS(run)
	// RerunTask / CancelRun reload the run before acting, so flipping the
	// stored row to Succeeded now forces the service's phase check to pass
	// (it still saw Running at construction) while the write must lose.
	rs.mu.Lock()
	rs.runs[run.ID].Phase = runnerapi.PipelineRunSucceeded
	rs.mu.Unlock()

	err := svc.CancelRun(context.Background(), run.ID, "alice")
	if err == nil {
		t.Fatal("CancelRun reported success for a run that is already Succeeded")
	}
	status, ok := asCoded(err)
	if !ok {
		t.Fatalf("error type = %T, want a coded APIError", err)
	}
	if status != 409 {
		t.Fatalf("status = %d, want 409", status)
	}
	if row, _ := svc.repo.GetByID(run.ID); row.Phase != runnerapi.PipelineRunSucceeded {
		t.Fatalf("run phase = %s, want Succeeded preserved", row.Phase)
	}
}

// Rerunning a task on a Failed run must reopen the run (Failed -> Pending)
// before enqueueing the resume segment; otherwise the exec Job runs while
// the run row stays Failed forever (ApplyStatus drops frames on a terminal
// run).
func TestRerunTask_FailedRun_ReopensBeforeEnqueue(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRName: "pr-reopen", Phase: runnerapi.PipelineRunFailed}
	svc, _ := controlServiceCAS(run)

	if err := svc.RerunTask(context.Background(), run.ID, "build", "alice", false); err != nil {
		t.Fatalf("RerunTask: %v", err)
	}
	row, _ := svc.repo.GetByID(run.ID)
	if row.Phase != runnerapi.PipelineRunRunning {
		t.Fatalf("run phase after rerun = %s, want Running (reopened then launched)", row.Phase)
	}
}

// A rerun on a run that is no longer Failed must not be treated as a
// reopen; on a Cancelled run it must not enqueue a resume segment at all.
func TestRerunTask_CancelledRun_DoesNotReopen(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRName: "pr-cas", Phase: runnerapi.PipelineRunCancelled}
	svc, _ := controlServiceCAS(run)

	_ = svc.RerunTask(context.Background(), run.ID, "build", "alice", false)
	store := svc.dispatchRepo.(*fakeDispatchStore)
	store.mu.Lock()
	n := len(store.jobs)
	store.mu.Unlock()
	if n != 1 {
		t.Fatalf("dispatch jobs = %d, want only the seeded apply (no resume segment for a Cancelled run)", n)
	}
}

// Mint failure on a Failed-run rerun surfaces as an error.
func TestRerunTask_FailedRun_MintFailure(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRName: "pr-mint", Phase: runnerapi.PipelineRunFailed}
	svc, _ := controlServiceCAS(run)
	svc.runTokenMinter = runtoken.NewMinter([]byte{}, 0)

	if err := svc.RerunTask(context.Background(), run.ID, "build", "alice", false); err == nil {
		t.Fatal("RerunTask succeeded despite mint failure")
	}
}

// A latest-config rerun must be rejected up front when the hub cannot honour
// it (no pinner wired), and the rejection must leave the run untouched: no
// phase reopen, no resume segment. Silently falling back to the trigger-time
// config would report a refresh that never happened.
func TestRerunTask_UseLatestConfig_WithoutPinner_RejectsAndLeavesRunAlone(t *testing.T) {
	run := &models.PipelineRun{ID: uuid.New(), EnvironmentID: uuid.New(), CRName: "pr-latest", Phase: runnerapi.PipelineRunFailed}
	svc, _ := controlServiceCAS(run)

	err := svc.RerunTask(context.Background(), run.ID, "build", "alice", true)
	if err == nil {
		t.Fatal("RerunTask(useLatestConfig) succeeded without a config pinner")
	}
	if status, ok := asCoded(err); !ok || status != 400 {
		t.Fatalf("error = %v (coded=%v), want a 400 APIError", err, ok)
	}
	if row, _ := svc.repo.GetByID(run.ID); row.Phase != runnerapi.PipelineRunFailed {
		t.Fatalf("run phase = %s, want Failed preserved", row.Phase)
	}
	store := svc.dispatchRepo.(*fakeDispatchStore)
	store.mu.Lock()
	n := len(store.jobs)
	store.mu.Unlock()
	if n != 1 {
		t.Fatalf("dispatch jobs = %d, want only the seeded apply (no segment for a rejected rerun)", n)
	}
}
