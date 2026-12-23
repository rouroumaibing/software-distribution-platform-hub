package rollout

import (
	"context"
	"testing"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// fakeTarget drives the controller with a scripted workload view and records
// every weight application. It implements TargetClient without a cluster.
type fakeTarget struct {
	view           WorkloadView
	observeErr     error
	applyErr       error
	applied        []applyCall
	observeN       int
	reflectApplied bool
	healthFn       func(canaryReplicas, weight int32) bool
}

type applyCall struct {
	canary, stable, weight int32
}

func (f *fakeTarget) Observe(_ context.Context, _, _ string, _ *RolloutSpecView) (WorkloadView, error) {
	f.observeN++
	view := f.view
	// Reflect the last applied canary replica count so multi-stage rollback
	// (RollingBack → canary scaled to 0 → RolledBack) can converge like a real
	// cluster would.
	if f.reflectApplied && len(f.applied) > 0 {
		last := f.applied[len(f.applied)-1]
		view.CanaryDesired = last.canary
		view.CanaryReady = last.canary // pods settle instantly in the fake
		view.Healthy = f.healthFn(last.canary, last.weight)
	}
	return view, f.observeErr
}

func (f *fakeTarget) ApplyWeight(_ context.Context, _, _ string, c, s, w int32, _ *RolloutSpecView) error {
	f.applied = append(f.applied, applyCall{c, s, w})
	return f.applyErr
}

func oneStepSpec() runnerapi.RolloutSpec {
	w := int32(100)
	return runnerapi.RolloutSpec{
		WorkloadRef: "app",
		StableImage: "s", CanaryImage: "c",
		Steps: []runnerapi.CanaryStep{{SetWeight: &w}},
		HealthCheck: runnerapi.HealthCheckSpec{
			Type: runnerapi.HealthCheckPodReady, IntervalSeconds: 1, FailureThreshold: 3,
		},
		TrafficRouting: runnerapi.TrafficRoutingSpec{Type: runnerapi.TrafficRoutingDeploymentWeight},
		AutoRollback:   true,
	}
}

func TestControllerAdvanceToHealthy(t *testing.T) {
	replicas := int32(4)
	f := &fakeTarget{
		view:           WorkloadView{TotalReplicas: replicas, Healthy: true},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	var snaps []Snapshot
	var results []Result
	c := NewController("ns", oneStepSpec(), f,
		func(s Snapshot) { snaps = append(snaps, s) },
		func(r Result) { results = append(results, r) })

	// engine advances one step per healthy tick: tick1 scales to weight 100,
	// tick2 consumes step0 (index→1), tick3 sees index>=len → Healthy.
	for i := 0; i < 4; i++ {
		c.Advance(context.Background())
	}

	if len(results) != 1 {
		t.Fatalf("expected exactly one terminal result, got %d", len(results))
	}
	if results[0].Phase != runnerapi.RolloutHealthy {
		t.Fatalf("expected Healthy terminal, got %s", results[0].Phase)
	}
	if len(snaps) < 1 {
		t.Fatal("expected at least one snapshot")
	}
	if len(f.applied) < 1 {
		t.Fatal("expected at least one weight application")
	}
	// Terminal result must not fire twice on further ticks.
	c.Advance(context.Background())
	if len(results) != 1 {
		t.Fatalf("onDone must fire once, got %d", len(results))
	}
}

func TestControllerRollbackOnUnhealthy(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{TotalReplicas: 4},
		reflectApplied: true,
		// pods are ready but the probe keeps failing → failures accumulate,
		// then RollingBack scales canary to 0 and the view follows.
		healthFn: func(canaryReplicas, _ int32) bool { return false },
	}
	var results []Result
	c := NewController("ns", oneStepSpec(), f, nil, func(r Result) { results = append(results, r) })
	// scaling → 3 failing ticks → RollingBack → canary=0 → RolledBack.
	for i := 0; i < 12; i++ {
		c.Advance(context.Background())
	}

	if len(results) != 1 {
		t.Fatalf("expected one terminal result after rollback, got %d", len(results))
	}
	if results[0].Phase != runnerapi.RolloutRolledBack {
		t.Fatalf("expected RolledBack terminal, got %s", results[0].Phase)
	}
	// Final applied call must pin canary to zero.
	last := f.applied[len(f.applied)-1]
	if last.canary != 0 {
		t.Fatalf("rollback must scale canary to 0, got %d", last.canary)
	}
}

func TestControllerExplicitRollbackControl(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{CanaryReady: 2, CanaryDesired: 2, TotalReplicas: 4, Healthy: true},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	var results []Result
	c := NewController("ns", oneStepSpec(), f, nil, func(r Result) { results = append(results, r) })
	if err := c.Control(context.Background(), ControlRollback); err != nil {
		t.Fatalf("rollback control: %v", err)
	}
	// Control rollback pins weight to 0 and enters RollingBack; the following
	// tick observes canary=0 and settles to RolledBack.
	c.Advance(context.Background())
	if len(results) != 1 || results[0].Phase != runnerapi.RolloutRolledBack {
		t.Fatalf("explicit rollback must terminal RolledBack, got %+v", results)
	}
	last := f.applied[len(f.applied)-1]
	if last.canary != 0 || last.weight != 0 {
		t.Fatalf("explicit rollback must pin canary/weight to 0, got %+v", last)
	}
}

func TestControllerPauseThenPromote(t *testing.T) {
	f := &fakeTarget{view: WorkloadView{CanaryReady: 4, CanaryDesired: 4, TotalReplicas: 4, Healthy: true}}
	var snaps []Snapshot
	c := NewController("ns", oneStepSpec(), f, func(s Snapshot) { snaps = append(snaps, s) }, nil)
	if err := c.Control(context.Background(), ControlPause); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if got := snaps[len(snaps)-1].Phase; got != runnerapi.RolloutPaused {
		t.Fatalf("expected Paused snapshot, got %s", got)
	}
	before := f.observeN
	if err := c.Control(context.Background(), ControlPromote); err != nil {
		t.Fatalf("promote: %v", err)
	}
	if f.observeN != before {
		t.Fatal("control must not perform target I/O beyond rollback")
	}
}

func TestControllerObserveFailureRetriesWithoutAdvancing(t *testing.T) {
	f := &fakeTarget{observeErr: context.DeadlineExceeded}
	var snaps []Snapshot
	c := NewController("ns", oneStepSpec(), f, func(s Snapshot) { snaps = append(snaps, s) }, nil)
	if _, err := c.Advance(context.Background()); err == nil {
		t.Fatal("expected observe error propagated")
	}
	if len(snaps) != 0 || len(f.applied) != 0 {
		t.Fatal("failed observe must not snapshot or apply weight")
	}
}
