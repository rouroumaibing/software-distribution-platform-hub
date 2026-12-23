package rollout

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/canary"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// ControlAction is an operator's progressive-delivery command. It maps 1:1
// to runnerapi.RolloutAction but lives here so the controller has no wire dep.
type ControlAction string

const (
	ControlPause    ControlAction = "pause"
	ControlPromote  ControlAction = "promote"
	ControlRollback ControlAction = "rollback"
)

// Controller drives one rollout to a terminal phase. It holds the mutable
// decision state in memory (D4: process state + rollout_runs snapshot) and
// delegates all target I/O to a TargetClient. Every Advance tick:
//
//	observe → canary.Evaluate → apply weight/rollback → update status → snapshot.
//
// It is deliberately single-threaded per instance; the poller owns one
// Controller per rollout and serializes Advance + Control on its goroutine.
type Controller struct {
	namespace string
	spec      runnerapi.RolloutSpec
	state     canary.State
	client    TargetClient
	// specView is derived once from spec for the target client.
	specView RolloutSpecView
	// snapshot is called after every tick with the up-to-date decision state.
	snapshot func(Snapshot)
	// onDone is called once when the rollout reaches a terminal phase.
	onDone      func(result Result)
	done        bool
	lastMessage string
}

// Snapshot is the hub-table projection of one tick (feeds rollout_runs).
type Snapshot struct {
	Phase            runnerapi.RolloutPhase
	CurrentStepIndex int32
	CurrentWeight    int32
	ConsecutiveFails int32
	CanaryReplicas   int32
	StableReplicas   int32
	Message          string
}

// Result is the terminal outcome handed back to the orchestrator so the
// release task can be marked Succeeded (healthy/rolled-back) or Failed.
type Result struct {
	Phase   runnerapi.RolloutPhase
	Weight  int32
	Message string
}

// NewController builds a controller for one rollout. spec comes verbatim from
// the trigger-time pipeline payload (the canary sub-spec of a Release task).
func NewController(namespace string, spec runnerapi.RolloutSpec, client TargetClient, snapshot func(Snapshot), onDone func(Result)) *Controller {
	c := &Controller{
		namespace: namespace,
		spec:      spec,
		client:    client,
		snapshot:  snapshot,
		onDone:    onDone,
		state: canary.State{
			Spec:   spec,
			Status: canary.Status{Phase: runnerapi.RolloutProgressing},
		},
		specView: RolloutSpecView{
			WorkloadRef:   spec.WorkloadRef,
			Replicas:      spec.Replicas,
			CanaryImage:   spec.CanaryImage,
			HealthType:    string(spec.HealthCheck.Type),
			HTTPPath:      spec.HealthCheck.HTTPPath,
			FailureThresh: spec.HealthCheck.FailureThreshold,
			TrafficType:   string(spec.TrafficRouting.Type),
			IngressRef:    spec.TrafficRouting.IngressRef,
		},
	}
	return c
}

// Advance performs one observation→decision→apply cycle. It returns the
// requeue interval the engine asks for (0 for terminal phases).
func (c *Controller) Advance(ctx context.Context) (time.Duration, error) {
	if c.done {
		return 0, nil
	}
	view, err := c.client.Observe(ctx, c.namespace, c.spec.WorkloadRef, &c.specView)
	if err != nil {
		return 0, fmt.Errorf("rollout observe %s: %w", c.spec.WorkloadRef, err)
	}
	d := canary.Evaluate(&c.state, view.CanaryReady, view.CanaryDesired, view.TotalReplicas, view.Healthy)
	c.applyDecisionState(d)
	if err := c.client.ApplyWeight(ctx, c.namespace, c.spec.WorkloadRef, d.CanaryReplicas, d.StableReplicas, d.CurrentWeight, &c.specView); err != nil {
		return 0, fmt.Errorf("rollout apply weight %s: %w", c.spec.WorkloadRef, err)
	}
	c.emitSnapshot(d)
	c.checkTerminal(d)
	return d.RequeueAfter, nil
}

// Control applies an operator command. pause/promote/rollback override the
// engine's next step by rewriting the mutable status before the next tick.
func (c *Controller) Control(ctx context.Context, action ControlAction) error {
	if c.done {
		return fmt.Errorf("rollout already finished")
	}
	switch action {
	case ControlRollback:
		d := canary.RollbackDecision(&c.state, c.currentTotal())
		c.applyDecisionState(d)
		if err := c.client.ApplyWeight(ctx, c.namespace, c.spec.WorkloadRef, d.CanaryReplicas, d.StableReplicas, d.CurrentWeight, &c.specView); err != nil {
			return fmt.Errorf("rollout rollback apply: %w", err)
		}
		c.emitSnapshot(d)
		c.checkTerminal(d)
	case ControlPause:
		c.state.Status.Phase = runnerapi.RolloutPaused
		// Pause holds at the current step; do not advance the step index.
		c.emitSnapshot(canary.Decision{
			Phase:            c.state.Status.Phase,
			CurrentStepIndex: c.state.Status.CurrentStepIndex,
			CurrentWeight:    c.state.Status.CurrentWeight,
			Message:          "paused by operator",
		})
	case ControlPromote:
		// Advance to the next step immediately by clearing a pause clock and
		// moving past the current step; the next tick evaluates health at the
		// new weight. If already at the last step, jump to full weight.
		c.state.Status.PauseStartTime = nil
		c.state.Status.PauseStepIndex = 0
		if c.state.Status.CurrentStepIndex < int32(len(c.spec.Steps)) {
			c.state.Status.CurrentStepIndex++
		}
		c.state.Status.Phase = runnerapi.RolloutProgressing
	default:
		return fmt.Errorf("unknown rollout control %q", action)
	}
	return nil
}

// currentTotal returns the effective replica total for rollback sizing.
func (c *Controller) currentTotal() int32 {
	if c.spec.Replicas != nil {
		return *c.spec.Replicas
	}
	return 2 // same fallback as canary engine when no live replicas are known
}

// applyDecisionState copies a decision into the mutable status.
func (c *Controller) applyDecisionState(d canary.Decision) {
	c.state.Status.Phase = d.Phase
	c.state.Status.CurrentStepIndex = d.CurrentStepIndex
	c.state.Status.CurrentWeight = d.CurrentWeight
	c.state.Status.ConsecutiveFailures = d.ConsecutiveFailures
	if d.Message != "" {
		c.lastMessage = d.Message
	}
}

func (c *Controller) emitSnapshot(d canary.Decision) {
	if c.snapshot == nil {
		return
	}
	msg := d.Message
	if msg == "" {
		msg = c.lastMessage
	}
	c.snapshot(Snapshot{
		Phase:            c.state.Status.Phase,
		CurrentStepIndex: c.state.Status.CurrentStepIndex,
		CurrentWeight:    c.state.Status.CurrentWeight,
		ConsecutiveFails: c.state.Status.ConsecutiveFailures,
		CanaryReplicas:   d.CanaryReplicas,
		StableReplicas:   d.StableReplicas,
		Message:          msg,
	})
}

// checkTerminal fires onDone once for phases that end the progression.
func (c *Controller) checkTerminal(d canary.Decision) {
	if c.done || !isTerminal(c.state.Status.Phase) {
		return
	}
	c.done = true
	if c.onDone != nil {
		c.onDone(Result{Phase: c.state.Status.Phase, Weight: c.state.Status.CurrentWeight, Message: c.lastMessage})
	}
}

// isTerminal reports phases that end the release task. RollingBack is
// deliberately NOT terminal: it is a transition where the engine has decided
// to revert but the canary Deployment has not yet scaled to zero; only the
// following tick (canaryDesired=0 && canaryReady=0) settles to RolledBack.
// Conflating the two would mark the release task done before traffic is fully
// reverted.
func isTerminal(p runnerapi.RolloutPhase) bool {
	switch p {
	case runnerapi.RolloutHealthy, runnerapi.RolloutDegraded,
		runnerapi.RolloutFailed, runnerapi.RolloutRolledBack:
		return true
	}
	return false
}

// PauseClock exposes the timed-pause fields for the poller to persist across
// restarts if needed (kept in-memory for now per D4).
func (c *Controller) PauseClock() (*metav1.Time, int32) {
	return c.state.Status.PauseStartTime, c.state.Status.PauseStepIndex
}
