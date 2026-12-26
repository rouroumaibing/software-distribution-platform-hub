package executor

// hub#113: a dispatched row whose exec Job died without a segment-done frame
// (evicted, OOM-killed, node drained, Job deleted by hand) used to park in
// dispatched forever: the callback never arrives, ReapTimedOut only scanned
// dispatching, and the row kept holding a concurrency slot. The reaper now
// probes each stale dispatched row's Job and reclaims only those whose Job is
// gone; a live Job is touched, a lookup error leaves the row for the next
// sweep. These tests pin all four outcomes.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

func dispatchedJob(podRef string) models.DispatchJob {
	j := models.DispatchJob{
		ID:            uuid.New(),
		PipelineRunID: uuid.New(),
		TargetID:      uuid.New(),
		State:         models.DispatchJobDispatched,
		ExecKind:      models.ExecKindKubernetes,
		ExecPodRef:    podRef,
	}
	return j
}

func TestReapOrphanedDispatched_JobGoneIsReclaimed(t *testing.T) {
	gone := dispatchedJob("sdp-workflow/sdp-exec-gone")
	store := &fakeStore{staleDispatched: []models.DispatchJob{gone}}
	driver := &fakeDriver{exists: map[string]bool{}} // nothing alive
	e := testExecutor(store, driver, &fakeResolver{})

	if err := e.ReapTimedOut(context.Background()); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(driver.probed) != 1 || driver.probed[0] != "sdp-workflow/sdp-exec-gone" {
		t.Fatalf("probe = %v, want exactly the stale dispatched row", driver.probed)
	}
	if len(store.failed) != 1 || store.failed[0] != gone.ID {
		t.Fatalf("failed = %v, want the orphaned row re-entering retry", store.failed)
	}
	if len(store.touched) != 0 {
		t.Fatalf("touched = %v, want none (Job is gone)", store.touched)
	}
	// The Job is gone but its Secret (no owner reference) may remain and
	// would make the retry's CreateSecret fail with AlreadyExists, so the
	// reclaim must also run the cleanup pair.
	if len(driver.deleted) != 1 || driver.deleted[0] != "sdp-workflow/sdp-exec-gone" {
		t.Fatalf("deleted = %v, want the cleanup pair run for the orphaned row", driver.deleted)
	}
}

func TestReapOrphanedDispatched_LiveJobIsTouchedNotReclaimed(t *testing.T) {
	live := dispatchedJob("sdp-workflow/sdp-exec-live")
	store := &fakeStore{staleDispatched: []models.DispatchJob{live}}
	driver := &fakeDriver{exists: map[string]bool{"sdp-workflow/sdp-exec-live": true}}
	e := testExecutor(store, driver, &fakeResolver{})

	if err := e.ReapTimedOut(context.Background()); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(store.failed) != 0 {
		t.Fatalf("failed = %v, want none: a live Job must never be failed", store.failed)
	}
	if len(store.touched) != 1 || store.touched[0] != live.ID {
		t.Fatalf("touched = %v, want the live row refreshed so it is not re-probed next tick", store.touched)
	}
}

func TestReapOrphanedDispatched_ProbeErrorLeavesRowAlone(t *testing.T) {
	row := dispatchedJob("sdp-workflow/sdp-exec-unknown")
	store := &fakeStore{staleDispatched: []models.DispatchJob{row}}
	driver := &fakeDriver{existsErr: errors.New("api server unavailable")}
	e := testExecutor(store, driver, &fakeResolver{})

	if err := e.ReapTimedOut(context.Background()); err != nil {
		t.Fatalf("reap: %v (a probe error must not fail the sweep)", err)
	}
	if len(store.failed) != 0 || len(store.touched) != 0 {
		t.Fatalf("failed=%v touched=%v, want both empty: cannot tell ⇒ do nothing, retry next sweep", store.failed, store.touched)
	}
}

func TestReapOrphanedDispatched_MixedBatch(t *testing.T) {
	gone := dispatchedJob("sdp-workflow/sdp-exec-gone")
	live := dispatchedJob("sdp-workflow/sdp-exec-live")
	store := &fakeStore{staleDispatched: []models.DispatchJob{gone, live}}
	driver := &fakeDriver{exists: map[string]bool{"sdp-workflow/sdp-exec-live": true}}
	e := testExecutor(store, driver, &fakeResolver{})

	if err := e.ReapTimedOut(context.Background()); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(store.failed) != 1 || store.failed[0] != gone.ID {
		t.Fatalf("failed = %v, want only the gone row", store.failed)
	}
	if len(store.touched) != 1 || store.touched[0] != live.ID {
		t.Fatalf("touched = %v, want only the live row", store.touched)
	}
}
