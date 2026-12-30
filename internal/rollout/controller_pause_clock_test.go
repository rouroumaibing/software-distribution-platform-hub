package rollout

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// timedPauseSpec is [20%, pause(10ms), pause(10ms), 100%]: two consecutive
// timed pauses so a clock leaking from one step into the next is observable.
func timedPauseSpec(d time.Duration) runnerapi.RolloutSpec {
	return runnerapi.RolloutSpec{
		WorkloadRef: "app", StableImage: "s", CanaryImage: "c",
		Steps: []runnerapi.CanaryStep{
			{SetWeight: int32p(20)},
			{Pause: &runnerapi.PauseStep{Duration: &metav1.Duration{Duration: d}}},
			{Pause: &runnerapi.PauseStep{Duration: &metav1.Duration{Duration: d}}},
			{SetWeight: int32p(100)},
		},
		HealthCheck:    runnerapi.HealthCheckSpec{Type: runnerapi.HealthCheckPodReady, IntervalSeconds: 1},
		TrafficRouting: runnerapi.TrafficRoutingSpec{Type: runnerapi.TrafficRoutingDeploymentWeight},
	}
}

// TestControllerTimedPauseArmsClockAndAdvances is the hub#123 regression:
// the clock must start when the controller lands on a Duration pause step
// (it never did — PauseStartTime had no writer), and the walk must resume on
// its own once the duration elapses, without an operator promote.
func TestControllerTimedPauseArmsClockAndAdvances(t *testing.T) {
	f := &fakeTarget{view: WorkloadView{CanaryReady: 1, CanaryDesired: 1, TotalReplicas: 2, Healthy: true}}
	var last *Snapshot
	c := NewController("default", timedPauseSpec(50*time.Millisecond), f, func(s Snapshot) { cp := s; last = &cp }, nil, nil)

	// Tick until the controller has EVALUATED the first pause step. The tick
	// that advances INTO a step reports Progressing (the "leaving the previous
	// step" frame); the step itself is only evaluated on the following tick.
	for i := 0; i < 10 && (last == nil || last.CurrentStepIndex != 1 || last.Phase != runnerapi.RolloutPaused); i++ {
		c.Advance(context.Background())
	}
	if last == nil || last.CurrentStepIndex != 1 || last.Phase != runnerapi.RolloutPaused {
		t.Fatalf("expected to land on pause step 1, got %+v", last)
	}
	if last.PauseStartTime == nil {
		t.Fatal("REPRODUCED hub#123: on a Duration pause step but PauseStartTime is nil — clock never armed")
	}
	if last.PauseStepIndex != 1 {
		t.Fatalf("PauseStepIndex = %d, want 1 (the step the clock belongs to)", last.PauseStepIndex)
	}
	armedAt := *last.PauseStartTime

	// Before expiry the step index must not move.
	c.Advance(context.Background())
	if last.CurrentStepIndex != 1 || last.Phase != runnerapi.RolloutPaused {
		t.Fatalf("advanced before the pause elapsed: step=%d phase=%s", last.CurrentStepIndex, last.Phase)
	}

	// After expiry the walk must resume by itself. The expiry tick is the
	// "leaving pause 1" frame (Progressing, step=2, clock cleared); the NEXT
	// tick evaluates pause 2 and must re-arm the clock for it rather than
	// leaking step 1's stamp.
	time.Sleep(60 * time.Millisecond)
	c.Advance(context.Background())
	if last.CurrentStepIndex != 2 || last.Phase != runnerapi.RolloutProgressing {
		t.Fatalf("did not advance past elapsed pause: step=%d phase=%s", last.CurrentStepIndex, last.Phase)
	}
	if last.PauseStartTime != nil || last.PauseStepIndex != 0 {
		t.Fatalf("clock must be cleared on the frame that leaves pause 1: pauseStart=%v pauseStepIdx=%d", last.PauseStartTime, last.PauseStepIndex)
	}
	c.Advance(context.Background())
	if last.CurrentStepIndex != 2 || last.Phase != runnerapi.RolloutPaused {
		t.Fatalf("expected pause 2 to be evaluated and held, got step=%d phase=%s", last.CurrentStepIndex, last.Phase)
	}
	if last.PauseStartTime == nil || last.PauseStepIndex != 2 {
		t.Fatalf("second pause step must re-arm the clock: pauseStart=%v pauseStepIdx=%d", last.PauseStartTime, last.PauseStepIndex)
	}
	if !last.PauseStartTime.After(armedAt) {
		t.Fatalf("second pause re-used step 1's clock: %v not after %v", last.PauseStartTime, armedAt)
	}

	// Let the second pause elapse; the walk must finish at 100% / Healthy.
	time.Sleep(60 * time.Millisecond)
	for i := 0; i < 10 && last.Phase != runnerapi.RolloutHealthy; i++ {
		c.Advance(context.Background())
	}
	if last.Phase != runnerapi.RolloutHealthy || last.CurrentWeight != 100 {
		t.Fatalf("expected Healthy at 100%%, got phase=%s weight=%d step=%d", last.Phase, last.CurrentWeight, last.CurrentStepIndex)
	}
	if last.PauseStartTime != nil || last.PauseStepIndex != 0 {
		t.Fatalf("clock must be cleared once past all pause steps: pauseStart=%v pauseStepIdx=%d", last.PauseStartTime, last.PauseStepIndex)
	}
}

// TestControllerRestoreReArmsElapsedPauseClock guards the failover path: a
// Controller rebuilt from a snapshot whose clock has ALREADY elapsed must
// not stay paused forever — the first tick after restore evaluates expiry
// against the restored stamp and moves on.
func TestControllerRestoreReArmsElapsedPauseClock(t *testing.T) {
	elapsed := time.Now().Add(-time.Hour)
	f := &fakeTarget{view: WorkloadView{CanaryReady: 1, CanaryDesired: 1, TotalReplicas: 2, Healthy: true}}
	var last *Snapshot
	c := NewController("default", timedPauseSpec(time.Millisecond), f, func(s Snapshot) { cp := s; last = &cp }, nil, &Restore{
		CurrentStepIndex: 1, CurrentWeight: 20, PauseStartTime: &elapsed, PauseStepIndex: 1,
	})
	c.Advance(context.Background())
	if last.CurrentStepIndex != 2 || last.Phase != runnerapi.RolloutProgressing {
		t.Fatalf("restored controller ignored an already-elapsed pause clock: step=%d phase=%s", last.CurrentStepIndex, last.Phase)
	}
	// Next tick evaluates pause 2 and re-arms.
	c.Advance(context.Background())
	if last.CurrentStepIndex != 2 || last.Phase != runnerapi.RolloutPaused || last.PauseStartTime == nil || last.PauseStepIndex != 2 {
		t.Fatalf("clock not re-armed for the restored-into step: step=%d phase=%s pauseStart=%v pauseStepIdx=%d", last.CurrentStepIndex, last.Phase, last.PauseStartTime, last.PauseStepIndex)
	}
}
