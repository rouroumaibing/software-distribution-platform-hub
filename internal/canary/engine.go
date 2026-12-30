// Package canary holds the pure, K8s-free progressive-delivery decision
// logic, ported from the runner's pkg/canary into the hub as part of the
// hub-as-sole-control-plane refactor (PLANS #41, HUB-CONTROL-PLANE §3.2).
//
// The runner's copy took *sdpv1.Rollout (a K8s CR) as input. Here the
// CR is gone: State is a plain in-memory carrier built from hub-owned types
// (runnerapi.RolloutSpec / RolloutPhase), so the decision engine depends on
// nothing but type definitions. A hub-side tick poller feeds it the live
// canary replica counts and applies the returned Decision to the target
// workload via a target client; the engine itself performs no I/O.
//
// Decision semantics are byte-for-byte aligned with the runner engine: the
// runner's 16 unit cases were ported to engine_test.go and must stay green.
package canary

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// State is the CR-free carrier for one rollout's desired (Spec) and observed
// (Status) state. It replaces the runner's Rollout CR for decision purposes.
type State struct {
	Spec   runnerapi.RolloutSpec
	Status Status
}

// Status is the rollout progress the decision engine reads. Step/weight/
// failure/pause-clock fields live here rather than in the wire-level
// RolloutStatusSummary (which carries only the reflux projection).
type Status struct {
	Phase               runnerapi.RolloutPhase
	CurrentStepIndex    int32
	CurrentWeight       int32
	ConsecutiveFailures int32
	// PauseStartTime / PauseStepIndex form the timed-pause clock; set only
	// while holder is on a Duration-carrying pause step.
	PauseStartTime *metav1.Time
	PauseStepIndex int32
	// OperatorPaused is the operator's hold switch, kept apart from Phase on
	// purpose: Phase is the engine's view of progress and is also set to
	// Paused by a pause STEP, so overloading it for operator intent made the
	// next tick resume on its own (#91). While true, Evaluate never advances
	// the step walk; only Control(promote) clears it.
	OperatorPaused bool
}

// Decision is the result of Evaluate. The hub poller applies it: persist
// Status, scale the target stable/canary Deployments (DeploymentWeight) or
// patch the canary Ingress (IngressCanary), and requeue after RequeueAfter.
type Decision struct {
	Phase               runnerapi.RolloutPhase
	CurrentStepIndex    int32
	CurrentWeight       int32
	CanaryReplicas      int32
	StableReplicas      int32
	ConsecutiveFailures int32
	RequeueAfter        time.Duration
	Message             string
	// PauseStarted is true only on the tick that FIRST lands on a
	// Duration-carrying pause step (no clock armed yet). It tells the
	// controller to arm the timed-pause clock — the engine is pure and has
	// no clock of its own, so the controller owns "now" (hub#123).
	PauseStarted bool
}

// Evaluate computes the next Decision for a rollout. now is the current time
// injected by the caller so timed-pause expiry is deterministic under test.
//
//	canaryReady   = canary Deployment's Status.AvailableReplicas
//	canaryDesired = canary Deployment's Spec.Replicas (last scaled-to value)
//	totalReplicas = desired replica count of the stable workload
//	healthy       = whether the canary passes its HealthCheck at the current
//	                weight (PodReady: ready>=desired; HTTP/Prometheus: that
//	                AND the active probe result, computed by the hub poller)
//
// The engine walks the canary Steps: scale to a step's weight, wait for the
// canary pods Ready and healthy, then advance. Pause steps hold at the
// current weight. AutoRollback reverts to 0% canary once health fails past
// the threshold.
func Evaluate(s *State, canaryReady, canaryDesired, totalReplicas int32, healthy bool, now time.Time) Decision {
	spec := s.Spec
	status := s.Status

	// Mid-rollback hold: pin at 0% until the canary scales down, so a failing
	// canary cannot flap between rollback and scale-up. Checked BEFORE the
	// operator pause: a rollback is a safety action and must keep converging
	// to RolledBack even if an operator had paused earlier (Control refuses a
	// new pause during RollingBack, but a pause set before the engine decided
	// to roll back must not freeze the revert).
	if status.Phase == runnerapi.RolloutRollingBack {
		if canaryDesired <= 0 && canaryReady <= 0 {
			return decisionAt(status.CurrentStepIndex, 0, totalReplicas).
				with(runnerapi.RolloutRolledBack, "rollback complete").
				carryingFailures(status.ConsecutiveFailures)
		}
		return decisionAt(status.CurrentStepIndex, 0, totalReplicas).
			with(runnerapi.RolloutRollingBack, "rolling back to 0% canary").
			carryingFailures(status.ConsecutiveFailures).
			requeueEvery(healthInterval(spec))
	}

	// Operator hold: keep the current weight and step; nothing below may move
	// the walk forward. The hold is expressed as Phase=Paused for the wire
	// projection, but the flag — not the phase — is what keeps it in place.
	if status.OperatorPaused {
		return decisionAt(status.CurrentStepIndex, status.CurrentWeight, totalReplicas).
			with(runnerapi.RolloutPaused, "paused by operator").
			carryingFailures(status.ConsecutiveFailures).
			requeueEvery(healthInterval(spec))
	}

	// All steps consumed: rollout complete; keep the last weight.
	if status.CurrentStepIndex >= int32(len(spec.Steps)) {
		return decisionAt(status.CurrentStepIndex, status.CurrentWeight, totalReplicas).
			with(runnerapi.RolloutHealthy, "all steps complete")
	}

	step := spec.Steps[status.CurrentStepIndex]

	// Pause step: hold at the current weight. A Duration-carrying pause
	// resumes once the elapsed clock for THIS step has expired and healthy.
	if step.Pause != nil {
		d := decisionAt(status.CurrentStepIndex, status.CurrentWeight, totalReplicas).
			with(runnerapi.RolloutPaused, "paused at step")
		if step.Pause.Duration != nil {
			d.RequeueAfter = step.Pause.Duration.Duration
			// No clock armed for this step yet: signal the controller to arm
			// one. The controller owns "now" so this engine stays pure.
			if status.PauseStartTime == nil || status.PauseStepIndex != status.CurrentStepIndex {
				d.PauseStarted = true
				return d
			}
			if now.Sub(status.PauseStartTime.Time) >= step.Pause.Duration.Duration && healthy {
				d.Phase = runnerapi.RolloutProgressing
				d.CurrentStepIndex = status.CurrentStepIndex + 1
				d.Message = "pause elapsed, advancing"
			}
		}
		return d
	}

	// A malformed step (no setWeight, no pause) is skipped.
	if step.SetWeight == nil {
		return decisionAt(status.CurrentStepIndex+1, status.CurrentWeight, totalReplicas).
			with(runnerapi.RolloutProgressing, "step had no setWeight/pause, skipping")
	}

	target := *step.SetWeight

	// Still scaling toward the step's target weight — don't judge health yet.
	if status.CurrentWeight != target {
		return decisionAt(status.CurrentStepIndex, target, totalReplicas).
			with(runnerapi.RolloutProgressing, "scaling to weight").
			requeueEvery(healthInterval(spec))
	}

	// At the target weight: wait for Ready AND healthy.
	ready := canaryDesired > 0 && canaryReady >= canaryDesired && healthy
	if !ready {
		// Only "pods up but probe failed" counts toward the failure threshold,
		// so a slow-to-start canary isn't rolled back mid-scale.
		cf := status.ConsecutiveFailures
		podsReady := canaryDesired > 0 && canaryReady >= canaryDesired
		if podsReady && !healthy {
			cf++
		}
		if spec.AutoRollback && spec.HealthCheck.FailureThreshold > 0 && cf >= spec.HealthCheck.FailureThreshold {
			d := RollbackDecision(s, totalReplicas)
			d.CanaryReplicas = 0
			d.StableReplicas = totalReplicas
			d.Message = "health check failed past threshold, rolling back"
			return d
		}
		// Without auto-rollback, a canary past the threshold must stop as a
		// terminal Failed rollout rather than wait at the same weight forever.
		if !spec.AutoRollback && spec.HealthCheck.FailureThreshold > 0 && cf >= spec.HealthCheck.FailureThreshold {
			return decisionAt(status.CurrentStepIndex, target, totalReplicas).
				with(runnerapi.RolloutFailed, "health check failed past threshold, rollout failed").
				carryingFailures(cf)
		}
		return decisionAt(status.CurrentStepIndex, target, totalReplicas).
			with(runnerapi.RolloutProgressing, "waiting for canary health").
			carryingFailures(cf).
			requeueEvery(healthInterval(spec))
	}

	// Healthy at this weight: advance, pre-setting CurrentWeight to the next
	// step's target so the poller scales to it.
	nextWeight := target
	if status.CurrentStepIndex+1 < int32(len(spec.Steps)) {
		if nxt := spec.Steps[status.CurrentStepIndex+1]; nxt.SetWeight != nil {
			nextWeight = *nxt.SetWeight
		}
	}
	return decisionAt(status.CurrentStepIndex+1, nextWeight, totalReplicas).
		with(runnerapi.RolloutProgressing, "healthy at weight, advancing").
		requeueEvery(healthInterval(spec))
}

// decisionAt builds the four positional fields every Decision shares: the
// step index, the weight, and the canary/stable replica split that weight
// implies. Callers layer phase, message, failure count and requeue on top.
func decisionAt(stepIdx, weight, total int32) Decision {
	c := effectiveCanaryReplicas(weight, total)
	return Decision{
		CurrentStepIndex: stepIdx,
		CurrentWeight:    weight,
		CanaryReplicas:   c,
		StableReplicas:   total - c,
	}
}

func (d Decision) with(phase runnerapi.RolloutPhase, message string) Decision {
	d.Phase = phase
	d.Message = message
	return d
}

func (d Decision) carryingFailures(n int32) Decision {
	d.ConsecutiveFailures = n
	return d
}

func (d Decision) requeueEvery(interval time.Duration) Decision {
	d.RequeueAfter = interval
	return d
}

// RollbackDecision builds the Decision used when a health probe fails past
// the threshold: revert to 0% canary weight (stable takes all traffic).
func RollbackDecision(s *State, totalReplicas int32) Decision {
	return Decision{
		Phase:               runnerapi.RolloutRollingBack,
		CurrentStepIndex:    s.Status.CurrentStepIndex,
		CurrentWeight:       0,
		CanaryReplicas:      0,
		StableReplicas:      totalReplicas,
		ConsecutiveFailures: s.Status.ConsecutiveFailures + 1,
		Message:             "health check failed, rolling back",
	}
}

func weightReplicas(weight, total int32) int32 {
	if total <= 0 {
		return 0
	}
	return int32((int64(weight) * int64(total)) / 100)
}

// effectiveCanaryReplicas floors a positive weight that rounds to zero pods
// (e.g. 5% of 2 replicas) at one canary pod, so the health gate never waits
// on a canary that cannot exist. Weight 0 and zero-scale totals stay 0.
func effectiveCanaryReplicas(weight, total int32) int32 {
	if weight > 0 && total > 0 && weightReplicas(weight, total) == 0 {
		return 1
	}
	return weightReplicas(weight, total)
}

func healthInterval(spec runnerapi.RolloutSpec) time.Duration {
	if spec.HealthCheck.IntervalSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(spec.HealthCheck.IntervalSeconds) * time.Second
}
