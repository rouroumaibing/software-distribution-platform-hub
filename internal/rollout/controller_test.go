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
	// reflectTotal models a real cluster where ApplyWeight's stable scale is
	// what the next Observe reads back as TotalReplicas (hub#121): without
	// it the fake hides the denominator-drift bug.
	reflectTotal bool
	healthFn     func(canaryReplicas, weight int32) bool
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
		if f.reflectTotal {
			view.TotalReplicas = last.stable
		}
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
		func(r Result) { results = append(results, r) }, nil)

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
	c := NewController("ns", oneStepSpec(), f, nil, func(r Result) { results = append(results, r) }, nil)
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
	c := NewController("ns", oneStepSpec(), f, nil, func(r Result) { results = append(results, r) }, nil)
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
	c := NewController("ns", oneStepSpec(), f, func(s Snapshot) { snaps = append(snaps, s) }, nil, nil)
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
	c := NewController("ns", oneStepSpec(), f, func(s Snapshot) { snaps = append(snaps, s) }, nil, nil)
	if _, err := c.Advance(context.Background()); err == nil {
		t.Fatal("expected observe error propagated")
	}
	if len(snaps) != 0 || len(f.applied) != 0 {
		t.Fatal("failed observe must not snapshot or apply weight")
	}
}

// TestControllerTotalReplicasLockedAcrossTicks reproduces hub#121: the live
// stable Deployment's spec.replicas is rewritten by every ApplyWeight, so a
// controller that re-reads it as the weight denominator each tick feeds its
// own previous write back in and shrinks the workload to zero. The budget must
// be locked on the first observation (or taken from spec.Replicas) and never
// move again.
func TestControllerTotalReplicasLockedAcrossTicks(t *testing.T) {
	// Two steps so the controller keeps ticking after reaching weight 20.
	w20, w50 := int32(20), int32(50)
	spec := oneStepSpec()
	spec.Steps = []runnerapi.CanaryStep{{SetWeight: &w20}, {SetWeight: &w50}}

	// The fake models a real cluster: Observe reports whatever stable
	// replica count the last ApplyWidth wrote (reflectTotal), exactly like a
	// Deployment whose spec.replicas was scaled by the controller.
	f := &fakeTarget{
		view:           WorkloadView{TotalReplicas: 2, Healthy: true},
		reflectApplied: true,
		reflectTotal:   true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	var snaps []Snapshot
	c := NewController("ns", spec, f, func(s Snapshot) { snaps = append(snaps, s) }, nil, nil)

	for i := 0; i < 6; i++ {
		c.Advance(context.Background())
	}
	for _, a := range f.applied {
		if a.canary+a.stable != 2 {
			t.Fatalf("hub#121: replica budget drifted: tick applied canary=%d stable=%d (want sum 2)", a.canary, a.stable)
		}
	}
	// With a locked budget of 2 at weight 20: canary=ceil(0.4)=1, stable=1.
	last := f.applied[len(f.applied)-1]
	if last.canary != 1 || last.stable != 1 {
		t.Fatalf("expected canary=1 stable=1 at weight 20 with total 2, got %+v", last)
	}
	if len(snaps) == 0 || snaps[len(snaps)-1].StableReplicas != 1 {
		t.Fatalf("snapshot stable replicas must reflect locked budget, got %+v", snaps)
	}
}

// TestControllerSpecReplicasOverridesLiveStable: when spec.Replicas is set it
// is the budget even if the live stable Deployment reports a different count.
func TestControllerSpecReplicasOverridesLiveStable(t *testing.T) {
	r := int32(4)
	spec := oneStepSpec()
	spec.Replicas = &r
	f := &fakeTarget{
		view:           WorkloadView{TotalReplicas: 1, Healthy: true}, // live stable says 1
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	c := NewController("ns", spec, f, nil, nil, nil)
	c.Advance(context.Background())
	// weight 100 of 4 → canary=4 stable=0, NOT canary=1.
	if len(f.applied) == 0 || f.applied[0].canary != 4 {
		t.Fatalf("spec.Replicas must override live stable count: got %+v", f.applied)
	}
}

// hub#120: a Controller rebuilt by a new master restores the operator hold
// from the persisted snapshot — the first tick must stay Paused at the
// persisted weight instead of resuming the step walk.
func TestControllerRestoreKeepsOperatorPause(t *testing.T) {
	f := &fakeTarget{view: WorkloadView{TotalReplicas: 2, CanaryReady: 1, CanaryDesired: 1}, healthFn: func(_, _ int32) bool { return true }}
	var snaps []Snapshot
	c := NewController("ns", twoStepSpec(), f, func(s Snapshot) { snaps = append(snaps, s) }, nil, &Restore{
		CurrentStepIndex: 1, CurrentWeight: 50, OperatorPaused: true, ConsecutiveFailures: 2,
	})
	if _, err := c.Advance(context.Background()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if snaps[0].Phase != runnerapi.RolloutPaused {
		t.Fatalf("restored hold must keep the rollout paused, got %s", snaps[0].Phase)
	}
	if !snaps[0].OperatorPaused {
		t.Fatal("snapshot must carry the operator hold flag")
	}
	if snaps[0].CurrentWeight != 50 {
		t.Fatalf("restored hold must keep the persisted weight, got %d", snaps[0].CurrentWeight)
	}
	if snaps[0].ConsecutiveFails != 2 {
		t.Fatalf("failure counter must survive the handover, got %d", snaps[0].ConsecutiveFails)
	}
}

// hub#120: a restored Controller must not re-lock the replica budget on a
// stable count ApplyWeight already scaled down (hub#121). With no spec.Replicas
// the budget falls back to the default instead of the live stable count.
func TestControllerRestoreDoesNotRelockBudgetOnScaledStable(t *testing.T) {
	f := &fakeTarget{view: WorkloadView{TotalReplicas: 1}, healthFn: func(_, _ int32) bool { return true }}
	var snaps []Snapshot
	c := NewController("ns", oneStepSpec(), f, func(s Snapshot) { snaps = append(snaps, s) }, nil,
		&Restore{CurrentStepIndex: 0, CurrentWeight: 50})
	if _, err := c.Advance(context.Background()); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(snaps))
	}
	if got := snaps[0].CanaryReplicas + snaps[0].StableReplicas; got != defaultTotalReplicas {
		t.Fatalf("restored controller must use the default budget, not the scaled-down live count: got %d", got)
	}
}

func twoStepSpec() runnerapi.RolloutSpec {
	return runnerapi.RolloutSpec{
		WorkloadRef: "web",
		Steps:       []runnerapi.CanaryStep{{SetWeight: int32p(50)}, {SetWeight: int32p(100)}},
	}
}

func int32p(v int32) *int32 { return &v }
