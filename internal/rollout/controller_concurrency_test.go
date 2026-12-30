package rollout

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// TestControllerPauseHoldsAcrossTicks pins #91: after Control(pause) the
// engine must not move the weight on its own. Before the fix Evaluate never
// read the pause and the very next tick resumed Progressing.
func TestControllerPauseHoldsAcrossTicks(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{CanaryReady: 4, CanaryDesired: 4, TotalReplicas: 4, Healthy: true},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	var snaps []Snapshot
	c := NewController("ns", oneStepSpec(), f, func(s Snapshot) { snaps = append(snaps, s) }, nil, nil)
	// Tick once so the walk is at a real weight (20% → step target 100% path
	// starts at 0; advance until weight > 0).
	for i := 0; i < 2; i++ {
		if _, err := c.Advance(context.Background()); err != nil {
			t.Fatalf("advance %d: %v", i, err)
		}
	}
	if err := c.Control(context.Background(), ControlPause); err != nil {
		t.Fatalf("pause: %v", err)
	}
	heldWeight := c.state.Status.CurrentWeight
	heldStep := c.state.Status.CurrentStepIndex
	appliedAfterPause := len(f.applied)

	for i := 0; i < 5; i++ {
		if _, err := c.Advance(context.Background()); err != nil {
			t.Fatalf("advance after pause %d: %v", i, err)
		}
		if got := c.state.Status.Phase; got != runnerapi.RolloutPaused {
			t.Fatalf("tick %d after pause: phase = %s, want Paused (engine resumed on its own)", i, got)
		}
		if got := c.state.Status.CurrentWeight; got != heldWeight {
			t.Fatalf("tick %d after pause: weight = %d, want held %d", i, got, heldWeight)
		}
		if got := c.state.Status.CurrentStepIndex; got != heldStep {
			t.Fatalf("tick %d after pause: step index = %d, want held at %d", i, got, heldStep)
		}
	}
	// While paused the controller must not re-apply a different weight; it
	// may re-assert the held one, so only the weight values are checked.
	for _, a := range f.applied[appliedAfterPause:] {
		if a.weight != heldWeight {
			t.Fatalf("apply during pause used weight %d, want held %d", a.weight, heldWeight)
		}
	}
	last := snaps[len(snaps)-1]
	if last.Phase != runnerapi.RolloutPaused || last.Message != "paused by operator" {
		t.Fatalf("snapshot during pause = %+v, want Paused/paused by operator", last)
	}

	// Promote releases the hold: the next tick evaluates again.
	if err := c.Control(context.Background(), ControlPromote); err != nil {
		t.Fatalf("promote: %v", err)
	}
	if _, err := c.Advance(context.Background()); err != nil {
		t.Fatalf("advance after promote: %v", err)
	}
	if got := c.state.Status.Phase; got == runnerapi.RolloutPaused {
		t.Fatal("promote must release the pause; phase still Paused after a tick")
	}
}

// TestControllerPauseRefusedWhileRollingBack pins the safety ordering: a
// rollback must converge to RolledBack, so an operator cannot freeze it.
func TestControllerPauseRefusedWhileRollingBack(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return false },
	}
	c := NewController("ns", oneStepSpec(), f, nil, nil, nil)
	// Drive into RollingBack via failing health (threshold 3).
	for i := 0; i < 10; i++ {
		c.Advance(context.Background())
		if c.state.Status.Phase == runnerapi.RolloutRollingBack {
			break
		}
	}
	if c.state.Status.Phase != runnerapi.RolloutRollingBack {
		t.Fatalf("precondition: expected RollingBack, got %s", c.state.Status.Phase)
	}
	if err := c.Control(context.Background(), ControlPause); err == nil {
		t.Fatal("pause during RollingBack must be refused")
	}
	if c.state.Status.OperatorPaused {
		t.Fatal("refused pause must not set the hold flag")
	}
}

// TestControllerRollbackOverridesPause: a pause taken before the engine
// decides to roll back must not stop the revert from converging.
func TestControllerRollbackOverridesPause(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return false },
	}
	var results []Result
	c := NewController("ns", oneStepSpec(), f, nil, func(r Result) { results = append(results, r) }, nil)
	if err := c.Control(context.Background(), ControlPause); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if err := c.Control(context.Background(), ControlRollback); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	for i := 0; i < 4 && len(results) == 0; i++ {
		c.Advance(context.Background())
	}
	if len(results) != 1 || results[0].Phase != runnerapi.RolloutRolledBack {
		t.Fatalf("rollback must converge to RolledBack despite prior pause, got %+v", results)
	}
}

// TestControllerConcurrentControlAndAdvance runs under -race to pin #92:
// Control (from an HTTP handler) and Advance (poller tick) must not touch the
// controller state unsynchronized.
func TestControllerConcurrentControlAndAdvance(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{CanaryReady: 4, CanaryDesired: 4, TotalReplicas: 4, Healthy: true},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	var snaps atomic.Int32
	c := NewController("ns", oneStepSpec(), f, func(Snapshot) { snaps.Add(1) }, nil, nil)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(3)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				c.Control(context.Background(), ControlPause)
				c.Control(context.Background(), ControlPromote)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				c.Control(context.Background(), ControlRollback)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				c.Advance(context.Background())
			}
		}
	}()
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
}
