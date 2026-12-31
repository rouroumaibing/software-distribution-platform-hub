package repository

import (
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// SaveStatus must never take RetryCount from the frame: the rerun endpoint
// owns that counter, and the exec body (which has no notion of rerun
// generations) reports zero on every frame. A frame that would otherwise
// overwrite a hub-bumped counter back to zero is the regression this pins.
func TestTaskRunRepository_SaveStatusKeepsHubOwnedRetryCount(t *testing.T) {
	gdb := pgRepoDB(t)
	// SaveStatus takes a row lock on pipeline_runs; the table must exist.
	if err := gdb.AutoMigrate(&models.PipelineRun{}, &models.TaskRun{}, &models.TaskRunAttempt{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	runID := uuid.New()
	t.Cleanup(func() {
		// Delete only this test's rows: the DSN may be shared with other
		// packages that run in parallel against the same database.
		gdb.Exec(`DELETE FROM task_run_attempts WHERE task_run_id IN (SELECT id FROM task_runs WHERE pipeline_run_id = ?)`, runID)
		gdb.Exec(`DELETE FROM task_runs WHERE pipeline_run_id = ?`, runID)
		gdb.Exec(`DELETE FROM pipeline_runs WHERE id = ?`, runID)
	})

	repo := NewTaskRunRepository(gdb)
	if err := gdb.Create(&models.PipelineRun{ID: runID, CRName: "pr-rc", EnvironmentID: uuid.New()}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}

	// First frame creates the row.
	if err := repo.SaveStatus(runID, runnerapi.TaskRunStatusSummary{Name: "build", Phase: runnerapi.TaskRunRunning}); err != nil {
		t.Fatalf("first frame: %v", err)
	}
	// The rerun endpoint bumps the counter hub-side.
	if err := gdb.Model(&models.TaskRun{}).Where("pipeline_run_id = ? AND task_name = ?", runID, "build").
		Update("retry_count", 3).Error; err != nil {
		t.Fatalf("bump retry_count: %v", err)
	}
	// The next segment's frame reports the plain running state.
	if err := repo.SaveStatus(runID, runnerapi.TaskRunStatusSummary{Name: "build", Phase: runnerapi.TaskRunRunning}); err != nil {
		t.Fatalf("second frame: %v", err)
	}

	var tr models.TaskRun
	if err := gdb.Where("pipeline_run_id = ? AND task_name = ?", runID, "build").First(&tr).Error; err != nil {
		t.Fatalf("read: %v", err)
	}
	if tr.RetryCount != 3 {
		t.Errorf("RetryCount = %d after a zero-valued frame, want 3 (hub-owned)", tr.RetryCount)
	}
	if tr.Phase != runnerapi.TaskRunRunning {
		t.Errorf("Phase = %s, want Running (frame still drives phase)", tr.Phase)
	}
}

// ArchiveAttempt snapshots a live row under its producing segment and is
// idempotent per (task_run_id, dispatch_job_id): a rerun closure that
// revisits the same row must not produce a duplicate history entry.
func TestTaskRunRepository_ArchiveAttemptIsIdempotentPerSegment(t *testing.T) {
	gdb := pgRepoDB(t)
	if err := gdb.AutoMigrate(&models.TaskRun{}, &models.TaskRunAttempt{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	runID := uuid.New()
	row := &models.TaskRun{
		ID: uuid.New(), PipelineRunID: runID, TaskName: "build",
		Phase: runnerapi.TaskRunFailed, RetryCount: 2, Message: "exit 1",
	}
	t.Cleanup(func() {
		gdb.Exec(`DELETE FROM task_run_attempts WHERE task_run_id = ?`, row.ID)
		gdb.Exec(`DELETE FROM task_runs WHERE id = ?`, row.ID)
	})
	repo := NewTaskRunRepository(gdb)

	if err := gdb.Create(row).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}

	for i := 0; i < 2; i++ {
		if err := repo.ArchiveAttempt(row, "seg-1", "alice"); err != nil {
			t.Fatalf("archive #%d: %v", i+1, err)
		}
	}
	// A later segment archives a distinct entry.
	if err := repo.ArchiveAttempt(row, "seg-2", "bob"); err != nil {
		t.Fatalf("archive seg-2: %v", err)
	}

	var n int64
	if err := gdb.Model(&models.TaskRunAttempt{}).Where("task_run_id = ?", row.ID).Count(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Errorf("attempts = %d, want 2 (seg-1 deduped, seg-2 distinct)", n)
	}
	out, err := repo.ListAttempts(row.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(out) != 2 || out[0].DispatchJobID != "seg-1" || out[1].DispatchJobID != "seg-2" {
		t.Fatalf("order = %+v, want seg-1 then seg-2", out)
	}
	if out[0].Operator != "alice" || out[1].Operator != "bob" {
		t.Errorf("operators = %q,%q; want alice,bob", out[0].Operator, out[1].Operator)
	}
	if out[0].Phase != runnerapi.TaskRunFailed || out[0].RetryCount != 2 {
		t.Errorf("snapshot = %s r%d, want Failed r2", out[0].Phase, out[0].RetryCount)
	}
}
