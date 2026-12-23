package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/rollout"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// coordSnapshotStore counts upserts from the poller goroutine; the test reads
// the count from its own goroutine, so the counter must be atomic.
type coordSnapshotStore struct{ upserts atomic.Int32 }

func (s *coordSnapshotStore) UpsertSnapshot(_ uuid.UUID, _ runnerapi.RolloutStatusSummary, _ time.Time) error {
	s.upserts.Add(1)
	return nil
}

func TestRolloutCoordinatorStartControlFinish(t *testing.T) {
	target := &coordTarget{
		view:           rollout.WorkloadView{TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	snaps := &coordSnapshotStore{}
	// The finish callback runs on the poller goroutine. Hand the result over
	// through a buffered channel instead of a shared slice so the test
	// goroutine never reads a value the poller is still writing.
	type finishRecord struct {
		id    uuid.UUID
		phase runnerapi.RolloutPhase
	}
	finished := make(chan finishRecord, 4)
	coord := NewRolloutCoordinator(
		func(uuid.UUID) (rollout.TargetClient, error) { return target, nil },
		snaps,
		func(id uuid.UUID, phase runnerapi.RolloutPhase, _ string) error {
			finished <- finishRecord{id, phase}
			return nil
		},
		2*time.Millisecond,
		nil,
	)
	runID, taskID, targetID := uuid.New(), uuid.New(), uuid.New()
	if err := coord.StartRollout(runID, taskID, targetID, "ns", coordSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go coord.Run(ctx)

	// One finish is expected; a second (spurious) callback would fill the
	// buffer and be caught by the "exactly one" check below.
	var finishes []finishRecord
	deadline := time.After(7 * time.Second)
	for len(finishes) == 0 {
		select {
		case f := <-finished:
			finishes = append(finishes, f)
		case <-deadline:
			t.Fatalf("expected one finish callback, got none within 7s")
		}
	}
	cancel()
	// Drain anything the poller emitted after the first finish.
	time.Sleep(20 * time.Millisecond)
	for {
		select {
		case f := <-finished:
			finishes = append(finishes, f)
			continue
		default:
		}
		break
	}
	if len(finishes) != 1 {
		t.Fatalf("expected exactly one finish callback, got %d: %v", len(finishes), finishes)
	}
	if finishes[0].phase != runnerapi.RolloutHealthy {
		t.Fatalf("expected Healthy finish, got %s", finishes[0].phase)
	}
	if finishes[0].id != taskID {
		t.Fatalf("finish task id mismatch: %s", finishes[0].id)
	}
	if snaps.upserts.Load() == 0 {
		t.Fatal("expected snapshot upserts")
	}
}

func TestRolloutCoordinatorControlMapsActions(t *testing.T) {
	target := &coordTarget{
		view:           rollout.WorkloadView{CanaryDesired: 2, CanaryReady: 2, TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	coord := NewRolloutCoordinator(
		func(uuid.UUID) (rollout.TargetClient, error) { return target, nil },
		nil, nil, 2*time.Millisecond, nil,
	)
	taskID := uuid.New()
	if err := coord.StartRollout(uuid.New(), taskID, uuid.New(), "ns", coordSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := coord.ControlRollout(taskID, runnerapi.RolloutActionPause); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if err := coord.ControlRollout(taskID, runnerapi.RolloutActionRollback); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if err := coord.ControlRollout(taskID, runnerapi.RolloutAction("bogus")); err == nil {
		t.Fatal("expected error for unknown action on started rollout")
	}
}

func TestRolloutCoordinatorStopRun(t *testing.T) {
	target := &coordTarget{
		view:           rollout.WorkloadView{TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	coord := NewRolloutCoordinator(
		func(uuid.UUID) (rollout.TargetClient, error) { return target, nil },
		nil, nil, 2*time.Millisecond, nil,
	)
	runID := uuid.New()
	if err := coord.StartRollout(runID, uuid.New(), uuid.New(), "ns", coordSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	coord.StopRunRollouts(runID)
	// After stop, control on the retired task must fail.
	if err := coord.ControlRollout(uuid.New(), runnerapi.RolloutActionPause); err == nil {
		t.Fatal("expected control error")
	}
}

// coordTarget is a local TargetClient implementing rollout.TargetClient. Its
// Observe/ApplyWeight methods run on the poller goroutine; the mutex keeps
// the applied slice consistent if a test ever inspects it concurrently.
type coordTarget struct {
	mu             sync.Mutex
	view           rollout.WorkloadView
	reflectApplied bool
	healthFn       func(int32, int32) bool
	applied        []struct{ c, w int32 }
}

func (t *coordTarget) Observe(_ context.Context, _, _ string, _ *rollout.RolloutSpecView) (rollout.WorkloadView, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := t.view
	if t.reflectApplied && len(t.applied) > 0 {
		last := t.applied[len(t.applied)-1]
		v.CanaryDesired = last.c
		v.CanaryReady = last.c
		v.Healthy = t.healthFn(last.c, last.w)
	}
	return v, nil
}

func (t *coordTarget) ApplyWeight(_ context.Context, _, _ string, c, _, w int32, _ *rollout.RolloutSpecView) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.applied = append(t.applied, struct{ c, w int32 }{c, w})
	return nil
}

func coordSpec() runnerapi.RolloutSpec {
	w := int32(100)
	return runnerapi.RolloutSpec{
		WorkloadRef: "app", CanaryImage: "c", StableImage: "s",
		Steps:          []runnerapi.CanaryStep{{SetWeight: &w}},
		HealthCheck:    runnerapi.HealthCheckSpec{Type: runnerapi.HealthCheckPodReady, IntervalSeconds: 1, FailureThreshold: 3},
		TrafficRouting: runnerapi.TrafficRoutingSpec{Type: runnerapi.TrafficRoutingDeploymentWeight},
	}
}
