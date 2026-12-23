package repository

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// pgRepoDB opens a Postgres handle when RUN_REPO_TEST_DSN is set; the suite
// stays skipped by default so `go test ./...` works without a database.
// Row locking (FOR UPDATE) and advisory locks have no SQLite equivalent, so
// these semantics can only be exercised against a real Postgres.
func pgRepoDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("RUN_REPO_TEST_DSN")
	if dsn == "" {
		t.Skip("RUN_REPO_TEST_DSN not set — Postgres-backed repository semantics test skipped")
	}
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	if err := gdb.AutoMigrate(&models.RolloutRun{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		gdb.Exec(`DELETE FROM rollout_runs`)
		if sqlDB, err := gdb.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return gdb
}

// Concurrent status syncs for one rollout task must all land in step_history
// and on a single rollout_runs row. The runner may report the same task from
// overlapping sync attempts (retry after a slow ack), so a lost update here
// silently drops frames from the progression timeline.
func TestUpsertSnapshot_ConcurrentAppendsAreNotLost(t *testing.T) {
	gdb := pgRepoDB(t)
	repo := NewRolloutRunRepository(gdb)
	taskRunID := uuid.New()
	const writers, each = 4, 5

	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	start := make(chan struct{})
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < each; i++ {
				ts := runnerapi.RolloutStatusSummary{
					Phase: runnerapi.RolloutProgressing, CurrentStepIndex: i, CurrentWeight: i * 10,
					WorkloadRef: fmt.Sprintf("deploy/%d", w),
				}
				if err := repo.UpsertSnapshot(taskRunID, ts, time.Now()); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("UpsertSnapshot: %v", err)
	}

	var rows []models.RolloutRun
	if err := gdb.Where("task_run_id = ?", taskRunID).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected exactly 1 rollout_runs row for the task, got %d", len(rows))
	}
	var hist []map[string]any
	if err := json.Unmarshal(rows[0].StepHistory, &hist); err != nil {
		t.Fatalf("step_history is not a JSON array: %v", err)
	}
	if len(hist) != writers*each {
		t.Fatalf("step_history lost frames: got %d entries, want %d", len(hist), writers*each)
	}
}

// completion_time is stamped exactly on terminal phases (#83): RollingBack
// is a transition and must NOT stamp it; RolledBack and Failed are true end
// states and must. Before the fix the repository set was {Healthy, Degraded,
// RollingBack}, so a rolled-back release never got a completion_time and a
// mid-rollback one got it too early.
func TestUpsertSnapshot_CompletionTimeOnlyOnTerminalPhases(t *testing.T) {
	gdb := pgRepoDB(t)
	repo := NewRolloutRunRepository(gdb)
	cases := []struct {
		phase    runnerapi.RolloutPhase
		complete bool
	}{
		{runnerapi.RolloutProgressing, false},
		{runnerapi.RolloutPaused, false},
		{runnerapi.RolloutRollingBack, false},
		{runnerapi.RolloutHealthy, true},
		{runnerapi.RolloutDegraded, true},
		{runnerapi.RolloutFailed, true},
		{runnerapi.RolloutRolledBack, true},
	}
	for _, tc := range cases {
		id := uuid.New()
		ts := runnerapi.RolloutStatusSummary{Phase: tc.phase, WorkloadRef: "deploy/x"}
		if err := repo.UpsertSnapshot(id, ts, time.Now()); err != nil {
			t.Fatalf("%s: UpsertSnapshot: %v", tc.phase, err)
		}
		var row models.RolloutRun
		if err := gdb.Where("task_run_id = ?", id).First(&row).Error; err != nil {
			t.Fatalf("%s: read row: %v", tc.phase, err)
		}
		if (row.CompletionTime != nil) != tc.complete {
			t.Errorf("%s: completion_time set = %v, want %v", tc.phase, row.CompletionTime != nil, tc.complete)
		}
	}
}
