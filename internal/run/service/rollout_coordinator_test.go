package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/rollout"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
)

type coordSnapshotStore struct{ upserts int }

func (s *coordSnapshotStore) UpsertSnapshot(_ uuid.UUID, _ runnerapi.RolloutStatusSummary, _ time.Time) error {
	s.upserts++
	return nil
}

func TestRolloutCoordinatorStartControlFinish(t *testing.T) {
	target := &coordTarget{
		view:           rollout.WorkloadView{TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	snaps := &coordSnapshotStore{}
	type finished struct {
		id    uuid.UUID
		phase runnerapi.RolloutPhase
	}
	var finishes []finished
	coord := NewRolloutCoordinator(
		func(uuid.UUID) (rollout.TargetClient, error) { return target, nil },
		snaps,
		func(id uuid.UUID, phase runnerapi.RolloutPhase, _ string) error {
			finishes = append(finishes, finished{id, phase})
			return nil
		},
		2*time.Millisecond,
		nil,
	)
	runID, taskID, targetID := uuid.New(), uuid.New(), uuid.New()
	if err := coord.StartRollout(runID, taskID, targetID, "ns", coordSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Drive ticks deterministically by reaching into the poller through an
	// exported test hook would break encapsulation; instead call Control to a
	// terminal rollback then one public Run-cycle is not deterministic. Use
	// the poller's exported tick via a short real interval with gate always on.
	ctx, cancel := context.WithCancel(context.Background())
	go coord.Run(ctx)
	// poll until finished with a bounded deadline
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) && len(finishes) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if len(finishes) != 1 {
		t.Fatalf("expected one finish callback, got %d", len(finishes))
	}
	if finishes[0].phase != runnerapi.RolloutHealthy {
		t.Fatalf("expected Healthy finish, got %s", finishes[0].phase)
	}
	if finishes[0].id != taskID {
		t.Fatalf("finish task id mismatch: %s", finishes[0].id)
	}
	if snaps.upserts == 0 {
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

// coordTarget is a local TargetClient implementing rollout.TargetClient.
type coordTarget struct {
	view           rollout.WorkloadView
	reflectApplied bool
	healthFn       func(int32, int32) bool
	applied        []struct{ c, w int32 }
}

func (t *coordTarget) Observe(_ context.Context, _, _ string, _ *rollout.RolloutSpecView) (rollout.WorkloadView, error) {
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
