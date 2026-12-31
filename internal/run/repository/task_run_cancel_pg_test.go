package repository

import (
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// CancelActive moves exactly the tasks that never settled: Pending and
// Running become Cancelled, a task that already reached Succeeded, Failed or
// Skipped keeps the outcome it earned. The returned count is the number of
// rows actually moved, so the caller can tell a cancel that cut into
// in-flight work from one that landed after everything had settled.
func TestTaskRunRepository_CancelActive(t *testing.T) {
	gdb := pgRepoDB(t)
	if err := gdb.AutoMigrate(&models.TaskRun{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	runID := uuid.New()
	otherRun := uuid.New()
	t.Cleanup(func() {
		// Only this test's rows: the DSN may be shared with parallel packages.
		gdb.Exec(`DELETE FROM task_runs WHERE pipeline_run_id IN (?, ?)`, runID, otherRun)
	})
	seed := []models.TaskRun{
		{ID: uuid.New(), PipelineRunID: runID, TaskName: "pending", Phase: runnerapi.TaskRunPending},
		{ID: uuid.New(), PipelineRunID: runID, TaskName: "running", Phase: runnerapi.TaskRunRunning},
		{ID: uuid.New(), PipelineRunID: runID, TaskName: "ok", Phase: runnerapi.TaskRunSucceeded},
		{ID: uuid.New(), PipelineRunID: runID, TaskName: "bad", Phase: runnerapi.TaskRunFailed},
		{ID: uuid.New(), PipelineRunID: runID, TaskName: "skip", Phase: runnerapi.TaskRunSkipped},
		{ID: uuid.New(), PipelineRunID: otherRun, TaskName: "other-run-pending", Phase: runnerapi.TaskRunPending},
	}
	for i := range seed {
		if err := gdb.Create(&seed[i]).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	repo := NewTaskRunRepository(gdb)
	n, err := repo.CancelActive(runID, "tester")
	if err != nil {
		t.Fatalf("cancel active: %v", err)
	}
	if n != 2 {
		t.Fatalf("moved %d rows, want 2 (pending + running only)", n)
	}

	want := map[string]runnerapi.TaskRunPhase{
		"pending": runnerapi.TaskRunCancelled,
		"running": runnerapi.TaskRunCancelled,
		"ok":      runnerapi.TaskRunSucceeded,
		"bad":     runnerapi.TaskRunFailed,
		"skip":    runnerapi.TaskRunSkipped,
	}
	for name, phase := range want {
		var tr models.TaskRun
		if err := gdb.Where("pipeline_run_id = ? AND task_name = ?", runID, name).First(&tr).Error; err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if tr.Phase != phase {
			t.Errorf("task %s phase = %s, want %s", name, tr.Phase, phase)
		}
	}
	var moved models.TaskRun
	if err := gdb.Where("pipeline_run_id = ? AND task_name = ?", runID, "running").First(&moved).Error; err != nil {
		t.Fatalf("read running: %v", err)
	}
	if moved.Message != "cancelled by tester" {
		t.Errorf("message = %q, want operator attribution", moved.Message)
	}

	var other models.TaskRun
	if err := gdb.Where("pipeline_run_id = ?", otherRun).First(&other).Error; err != nil {
		t.Fatalf("read other: %v", err)
	}
	if other.Phase != runnerapi.TaskRunPending {
		t.Errorf("cancel leaked across runs: other run's task = %s", other.Phase)
	}

	// Idempotent: nothing left to move, so the second call returns zero.
	n, err = repo.CancelActive(runID, "tester")
	if err != nil || n != 0 {
		t.Fatalf("second cancel: n=%d err=%v, want 0/nil", n, err)
	}
}
