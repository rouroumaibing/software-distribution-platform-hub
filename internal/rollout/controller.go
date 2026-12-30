package rollout

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/canary"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ControlAction is an operator's progressive-delivery command. It maps 1:1
// to runnerapi.RolloutAction but lives here so the controller has no wire dep.
type ControlAction string

const (
	ControlPause    ControlAction = "pause"
	ControlPromote  ControlAction = "promote"
	ControlRollback ControlAction = "rollback"
)

// defaultTotalReplicas is the budget used when neither spec.Replicas nor a
// live stable Deployment has been observed yet (first tick against a
// not-yet-created workload). It matches the runner's historical default.
const defaultTotalReplicas int32 = 2

// Controller drives one rollout to a terminal phase. It holds the mutable
// decision state in memory (D4: process state + rollout_runs snapshot) and
// delegates all target I/O to a TargetClient. Every Advance tick:
//
//	observe → canary.Evaluate → apply weight/rollback → update status → snapshot.
//
// Advance and Control both run under mu: the poller ticks on its own
// goroutine while Control arrives from an HTTP handler, so the mutable
// state needs its own guard rather than relying on the caller's discipline.
// The snapshot / onDone callbacks run while mu is held and must not call
// back into this Controller.
type Controller struct {
	mu        sync.Mutex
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
	// totalReplicas is the locked replica budget the weight split is computed
	// against. It is taken from spec.Replicas when set; otherwise it is read
	// from the live stable Deployment exactly once (first tick) and never
	// again — ApplyWeight rewrites stable.spec.replicas every tick, so
	// re-reading it would feed the controller's own previous write back in as
	// the denominator and shrink the workload to zero within a few ticks
	// (hub#121).
	totalReplicas    int32
	totalReplicasSet bool
}

// Snapshot is the hub-table projection of one tick (feeds rollout_runs).
// Every decision-state field the Controller mutates is carried here so the
// row is a complete restore point after a master failover (hub#120).
type Snapshot struct {
	Phase            runnerapi.RolloutPhase
	CurrentStepIndex int32
	CurrentWeight    int32
	ConsecutiveFails int32
	CanaryReplicas   int32
	StableReplicas   int32
	Message          string
	OperatorPaused   bool
	PauseStartTime   *time.Time
	PauseStepIndex   int32
}

// Result is the terminal outcome handed back to the orchestrator so the
// release task can be marked Succeeded (healthy/rolled-back) or Failed.
type Result struct {
	Phase   runnerapi.RolloutPhase
	Weight  int32
	Message string
}

// Restore is the decision state a Controller starts from when it is rebuilt
// by a new master (hub#120). Phase is deliberately absent: the engine
// re-derives it from live replica counts on the first tick, and restoring a
// transient phase such as RollingBack could pin the Controller there.
type Restore struct {
	CurrentStepIndex    int32
	CurrentWeight       int32
	OperatorPaused      bool
	PauseStartTime      *time.Time
	PauseStepIndex      int32
	ConsecutiveFailures int32
}

// NewController builds a controller for one rollout. spec comes verbatim from
// the trigger-time pipeline payload (the canary sub-spec of a Release task).
// restore is nil for a fresh rollout; non-nil when discovery rebuilds a
// Controller after a master failover.
func NewController(namespace string, spec runnerapi.RolloutSpec, client TargetClient, snapshot func(Snapshot), onDone func(Result), restore *Restore) *Controller {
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
	if spec.Replicas != nil && *spec.Replicas > 0 {
		c.totalReplicas = *spec.Replicas
		c.totalReplicasSet = true
	}
	if restore != nil {
		c.state.Status.CurrentStepIndex = restore.CurrentStepIndex
		c.state.Status.CurrentWeight = restore.CurrentWeight
		c.state.Status.OperatorPaused = restore.OperatorPaused
		if restore.PauseStartTime != nil {
			c.state.Status.PauseStartTime = &metav1.Time{Time: *restore.PauseStartTime}
		}
		c.state.Status.PauseStepIndex = restore.PauseStepIndex
		c.state.Status.ConsecutiveFailures = restore.ConsecutiveFailures
		// The replica budget was locked by the previous owner; a restored
		// Controller must not re-lock on a stable count that ApplyWeight has
		// already scaled down (hub#121). spec.Replicas wins when present.
		if !c.totalReplicasSet {
			c.totalReplicas = defaultTotalReplicas
			c.totalReplicasSet = true
		}
	}
	return c
}

// resolveTotalReplicas returns the locked replica budget. When spec.Replicas
// was set the value is fixed for the rollout's lifetime. Otherwise the first
// successful observation of the stable Deployment's spec.replicas becomes the
// budget; a later tick that observes a different value (because ApplyWeight
// scaled the stable workload) must NOT override it.
func (c *Controller) resolveTotalReplicas(observed int32) int32 {
	if c.totalReplicasSet {
		return c.totalReplicas
	}
	if observed > 0 {
		c.totalReplicas = observed
		c.totalReplicasSet = true
		return observed
	}
	// Stable not observed yet (first tick, Deployment absent). Fall back to
	// the historical default the engine used before B-06; the next tick with
	// a live stable re-locks on the real count.
	return defaultTotalReplicas
}

// Advance performs one observation→decision→apply cycle. It returns the
// requeue interval the engine asks for (0 for terminal phases).
func (c *Controller) Advance(ctx context.Context) (time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return 0, nil
	}
	view, err := c.client.Observe(ctx, c.namespace, c.spec.WorkloadRef, &c.specView)
	if err != nil {
		return 0, fmt.Errorf("rollout observe %s: %w", c.spec.WorkloadRef, err)
	}
	// Lock the budget before Evaluate: the weight split is a fraction of the
	// total, and the total must be stable across ticks even though ApplyWeight
	// mutates stable.spec.replicas below (hub#121).
	total := c.resolveTotalReplicas(view.TotalReplicas)
	now := time.Now()
	d := canary.Evaluate(&c.state, view.CanaryReady, view.CanaryDesired, total, view.Healthy, now)
	c.applyDecisionState(d, now)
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
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return fmt.Errorf("rollout already finished")
	}
	switch action {
	case ControlRollback:
		// Rollback overrides an operator hold: it is a safety action.
		c.state.Status.OperatorPaused = false
		d := canary.RollbackDecision(&c.state, c.currentTotal())
		c.applyDecisionState(d, time.Now())
		if err := c.client.ApplyWeight(ctx, c.namespace, c.spec.WorkloadRef, d.CanaryReplicas, d.StableReplicas, d.CurrentWeight, &c.specView); err != nil {
			return fmt.Errorf("rollout rollback apply: %w", err)
		}
		c.emitSnapshot(d)
		c.checkTerminal(d)
	case ControlPause:
		// A pause only makes sense while the walk can still move forward. In
		// RollingBack the engine must converge to RolledBack; in a terminal
		// phase there is nothing to hold.
		if c.state.Status.Phase == runnerapi.RolloutRollingBack {
			return fmt.Errorf("rollout is rolling back; pause is not applicable")
		}
		c.state.Status.OperatorPaused = true
		c.state.Status.Phase = runnerapi.RolloutPaused
		// Pause holds at the current step; do not advance the step index.
		c.emitSnapshot(canary.Decision{
			Phase:            c.state.Status.Phase,
			CurrentStepIndex: c.state.Status.CurrentStepIndex,
			CurrentWeight:    c.state.Status.CurrentWeight,
			CanaryReplicas:   effectiveHold(c.state.Status.CurrentWeight, c.currentTotal()),
			StableReplicas:   c.currentTotal() - effectiveHold(c.state.Status.CurrentWeight, c.currentTotal()),
			Message:          "paused by operator",
		})
	case ControlPromote:
		// Release the hold and move past the current step; the next tick
		// evaluates health at the new weight. If already at the last step,
		// jump to full weight.
		c.state.Status.OperatorPaused = false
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

// effectiveHold mirrors canary.effectiveCanaryReplicas for the pause snapshot
// so the emitted replica split matches what the engine would hold at.
func effectiveHold(weight, total int32) int32 {
	if weight > 0 && total > 0 && (weight*total)/100 == 0 {
		return 1
	}
	return (weight * total) / 100
}

// currentTotal returns the effective replica total for rollback sizing.
func (c *Controller) currentTotal() int32 {
	if c.spec.Replicas != nil {
		return *c.spec.Replicas
	}
	return 2 // same fallback as canary engine when no live replicas are known
}

// applyDecisionState copies a decision into the mutable status and owns the
// timed-pause clock's lifecycle (hub#123):
//
//   - arm:   the engine signalled PauseStarted (first tick on a Duration
//     pause step) -> stamp now and the step index.
//   - clear: the step index moved (timed expiry, operator promote, or a
//     skipped step) -> the clock belongs to the previous step and must
//     not leak into the next one.
//
// The engine never reads a clock itself; this is the single place "now"
// enters the decision state, which also keeps restore-after-failover
// (hub#120b) the only other writer.
func (c *Controller) applyDecisionState(d canary.Decision, now time.Time) {
	stepMoved := d.CurrentStepIndex != c.state.Status.CurrentStepIndex
	c.state.Status.Phase = d.Phase
	c.state.Status.CurrentStepIndex = d.CurrentStepIndex
	c.state.Status.CurrentWeight = d.CurrentWeight
	c.state.Status.ConsecutiveFailures = d.ConsecutiveFailures
	if d.Message != "" {
		c.lastMessage = d.Message
	}
	if stepMoved {
		c.state.Status.PauseStartTime = nil
		c.state.Status.PauseStepIndex = 0
	}
	if d.PauseStarted {
		c.state.Status.PauseStartTime = &metav1.Time{Time: now}
		c.state.Status.PauseStepIndex = d.CurrentStepIndex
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
	var pauseStart *time.Time
	if c.state.Status.PauseStartTime != nil {
		t := c.state.Status.PauseStartTime.Time
		pauseStart = &t
	}
	c.snapshot(Snapshot{
		Phase:            c.state.Status.Phase,
		CurrentStepIndex: c.state.Status.CurrentStepIndex,
		CurrentWeight:    c.state.Status.CurrentWeight,
		ConsecutiveFails: c.state.Status.ConsecutiveFailures,
		CanaryReplicas:   d.CanaryReplicas,
		StableReplicas:   d.StableReplicas,
		Message:          msg,
		OperatorPaused:   c.state.Status.OperatorPaused,
		PauseStartTime:   pauseStart,
		PauseStepIndex:   c.state.Status.PauseStepIndex,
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
//
// This is the single definition for the rollout lifecycle; the repository's
// completion_time stamping and the release-task mapping both go through
// runnerapi.IsRolloutTerminal / RolloutOutcome so the sets cannot drift (#83).
func isTerminal(p runnerapi.RolloutPhase) bool {
	return runnerapi.IsRolloutTerminal(p)
}
