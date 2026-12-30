package canary

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

func ptrI32(v int32) *int32 { return &v }

func mkState() *State {
	w := int32(50)
	return &State{
		Spec: runnerapi.RolloutSpec{
			WorkloadRef: "app",
			StableImage: "s",
			CanaryImage: "c",
			Steps:       []runnerapi.CanaryStep{{SetWeight: &w}},
			HealthCheck: runnerapi.HealthCheckSpec{
				Type:             runnerapi.HealthCheckPodReady,
				IntervalSeconds:  1,
				FailureThreshold: 3,
			},
			TrafficRouting: runnerapi.TrafficRoutingSpec{Type: runnerapi.TrafficRoutingDeploymentWeight},
			AutoRollback:   true,
		},
		Status: Status{CurrentStepIndex: 0, CurrentWeight: 0},
	}
}

func TestEvaluateScalingTowardWeight(t *testing.T) {
	s := mkState()
	d := Evaluate(s, 0, 0, 4, true, time.Now())
	if d.Phase != runnerapi.RolloutProgressing {
		t.Fatalf("expected Progressing while scaling, got %s", d.Phase)
	}
	if d.CurrentWeight != 50 {
		t.Fatalf("expected target weight 50, got %d", d.CurrentWeight)
	}
}

func TestEvaluateWaitingForPodsReady(t *testing.T) {
	s := mkState()
	s.Status.CurrentWeight = 50
	d := Evaluate(s, 0, 2, 4, false, time.Now())
	if d.ConsecutiveFailures != 0 {
		t.Fatalf("pods-not-ready should not increment failures, got %d", d.ConsecutiveFailures)
	}
	if d.Phase != runnerapi.RolloutProgressing {
		t.Fatalf("expected Progressing, got %s", d.Phase)
	}
}

func TestEvaluateHealthFailureCounts(t *testing.T) {
	s := mkState()
	s.Status.CurrentWeight = 50
	d := Evaluate(s, 2, 2, 4, false, time.Now())
	if d.ConsecutiveFailures != 1 {
		t.Fatalf("expected consecutive failures 1, got %d", d.ConsecutiveFailures)
	}
}

func TestEvaluateHealthFailureTriggersRollback(t *testing.T) {
	s := mkState()
	s.Status.CurrentWeight = 50
	s.Status.ConsecutiveFailures = 2
	d := Evaluate(s, 2, 2, 4, false, time.Now())
	if d.Phase != runnerapi.RolloutRollingBack {
		t.Fatalf("expected RollingBack past threshold, got %s", d.Phase)
	}
	if d.CanaryReplicas != 0 || d.StableReplicas != 4 {
		t.Fatalf("rollback must send 0 canary / all stable: canary=%d stable=%d",
			d.CanaryReplicas, d.StableReplicas)
	}
}

func TestEvaluateHealthyAdvances(t *testing.T) {
	s := mkState()
	s.Status.CurrentWeight = 50
	d := Evaluate(s, 2, 2, 4, true, time.Now())
	if d.CurrentStepIndex != 1 {
		t.Fatalf("expected to advance to step index 1, got %d", d.CurrentStepIndex)
	}
	if d.Phase != runnerapi.RolloutProgressing {
		t.Fatalf("expected Progressing (advancing), got %s", d.Phase)
	}
}

func TestEvaluateAllStepsComplete(t *testing.T) {
	s := mkState()
	s.Status.CurrentStepIndex = 1
	s.Status.CurrentWeight = 50
	d := Evaluate(s, 2, 2, 4, true, time.Now())
	if d.Phase != runnerapi.RolloutHealthy {
		t.Fatalf("expected Healthy when steps exhausted, got %s", d.Phase)
	}
}

func TestHTTPProbeHealthCheckType(t *testing.T) {
	s := mkState()
	s.Spec.HealthCheck.Type = runnerapi.HealthCheckHTTPProbe
	s.Spec.HealthCheck.HTTPPath = "/healthz"
	s.Status.CurrentWeight = 50
	d := Evaluate(s, 2, 2, 4, false, time.Now())
	if d.ConsecutiveFailures != 1 {
		t.Fatalf("HTTPProbe failure should count, got %d", d.ConsecutiveFailures)
	}
}

func TestTimedPauseHoldsUntilElapsed(t *testing.T) {
	s := mkState()
	s.Spec.Steps = []runnerapi.CanaryStep{
		{SetWeight: ptrI32(50)},
		{Pause: &runnerapi.PauseStep{Duration: &metav1.Duration{Duration: 30 * time.Second}}},
		{SetWeight: ptrI32(100)},
	}
	s.Status.CurrentStepIndex = 1
	s.Status.CurrentWeight = 50
	d := Evaluate(s, 2, 2, 4, true, time.Now())
	if d.Phase != runnerapi.RolloutPaused {
		t.Fatalf("fresh pause should stay Paused, got %s", d.Phase)
	}
	if d.RequeueAfter != 30*time.Second {
		t.Fatalf("pause should requeue after its duration, got %v", d.RequeueAfter)
	}
	elapsed := metav1.NewTime(time.Now().Add(-time.Minute))
	s.Status.PauseStartTime = &elapsed
	s.Status.PauseStepIndex = 0
	d = Evaluate(s, 2, 2, 4, true, time.Now())
	if d.Phase != runnerapi.RolloutPaused {
		t.Fatalf("cross-step clock must not advance the pause, got %s", d.Phase)
	}
	s.Status.PauseStepIndex = 1
	d = Evaluate(s, 2, 2, 4, false, time.Now())
	if d.Phase != runnerapi.RolloutPaused {
		t.Fatalf("unhealthy pause must not advance, got %s", d.Phase)
	}
	recent := metav1.Now()
	s.Status.PauseStartTime = &recent
	d = Evaluate(s, 2, 2, 4, true, time.Now())
	if d.Phase != runnerapi.RolloutPaused {
		t.Fatalf("unelapsed pause must not advance, got %s", d.Phase)
	}
	s.Status.PauseStartTime = &elapsed
	d = Evaluate(s, 2, 2, 4, true, time.Now())
	if d.CurrentStepIndex != 2 {
		t.Fatalf("elapsed pause should advance to step 2, got %d", d.CurrentStepIndex)
	}
	if d.Phase != runnerapi.RolloutProgressing {
		t.Fatalf("expected Progressing after pause, got %s", d.Phase)
	}
}

func TestEvaluateHealthFailureWithoutAutoRollbackFails(t *testing.T) {
	s := mkState()
	s.Spec.AutoRollback = false
	s.Status.CurrentWeight = 50
	s.Status.ConsecutiveFailures = 2
	d := Evaluate(s, 2, 2, 4, false, time.Now())
	if d.Phase != runnerapi.RolloutFailed {
		t.Fatalf("expected Failed past threshold without auto-rollback, got %s", d.Phase)
	}
	if d.RequeueAfter != 0 {
		t.Fatalf("terminal Failed must not requeue, got %v", d.RequeueAfter)
	}
	if d.CurrentWeight != 50 {
		t.Fatalf("Failed holds the current weight, got %d", d.CurrentWeight)
	}
}

func TestEvaluateBelowThresholdWithoutAutoRollbackProgresses(t *testing.T) {
	s := mkState()
	s.Spec.AutoRollback = false
	s.Status.CurrentWeight = 50
	s.Status.ConsecutiveFailures = 1
	d := Evaluate(s, 2, 2, 4, false, time.Now())
	if d.Phase != runnerapi.RolloutProgressing {
		t.Fatalf("expected Progressing below threshold, got %s", d.Phase)
	}
}

func TestRollbackHoldsUntilCanaryScaledDown(t *testing.T) {
	s := mkState()
	s.Status.Phase = runnerapi.RolloutRollingBack
	s.Status.CurrentWeight = 50
	s.Status.ConsecutiveFailures = 3

	d := Evaluate(s, 1, 0, 4, false, time.Now())
	if d.Phase != runnerapi.RolloutRollingBack {
		t.Fatalf("mid-rollback must hold RollingBack, got %s", d.Phase)
	}
	if d.CurrentWeight != 0 || d.CanaryReplicas != 0 || d.StableReplicas != 4 {
		t.Fatalf("rollback hold must pin 0%% canary / all stable: %+v", d)
	}
	if d.ConsecutiveFailures != 3 {
		t.Fatalf("rollback hold must keep the failure count, got %d", d.ConsecutiveFailures)
	}

	d = Evaluate(s, 0, 0, 4, false, time.Now())
	if d.Phase != runnerapi.RolloutRolledBack {
		t.Fatalf("scaled-down canary must end RolledBack, got %s", d.Phase)
	}
	if d.CurrentWeight != 0 || d.CanaryReplicas != 0 {
		t.Fatalf("rollback completion must keep 0%% canary: %+v", d)
	}
}

func TestLowWeightFloorsAtOneCanaryReplica(t *testing.T) {
	w := int32(5)
	s := mkState()
	s.Spec.Steps = []runnerapi.CanaryStep{{SetWeight: &w}}

	d := Evaluate(s, 0, 0, 2, false, time.Now())
	if d.CurrentWeight != 5 || d.CanaryReplicas != 1 || d.StableReplicas != 1 {
		t.Fatalf("5%% of 2 replicas must floor at 1 canary pod: %+v", d)
	}

	s.Status.CurrentWeight = 5
	d = Evaluate(s, 1, 1, 2, true, time.Now())
	if d.CurrentStepIndex != 1 {
		t.Fatalf("healthy floored canary must advance, got step %d", d.CurrentStepIndex)
	}

	zero := int32(0)
	s.Status.CurrentWeight = 0
	s.Spec.Steps = []runnerapi.CanaryStep{{SetWeight: &zero}}
	d = Evaluate(s, 0, 0, 2, false, time.Now())
	if d.CanaryReplicas != 0 {
		t.Fatalf("weight 0 must keep 0 canary pods, got %d", d.CanaryReplicas)
	}
}
