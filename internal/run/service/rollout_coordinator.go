package service

// RolloutCoordinator bridges the hub-side progressive-delivery poller
// (internal/rollout) to the run service: it persists ticks onto rollout_runs,
// maps a terminal rollout onto the release task's phase, and re-enters the
// orchestrator so downstream tasks advance. It is the exec-track successor to
// the retired runner rollout_controller (HUB-CONTROL-PLANE §3.2, PLANS #41 S3).

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/rollout"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// RolloutDriver is the narrow surface PipelineRunService uses to start and
// control hub-owned rollouts. Kept as an interface so the service stays
// testable without a live poller (nil = rollout control disabled).
type RolloutDriver interface {
	StartRollout(runID, taskRunID, environmentID uuid.UUID, namespace string, spec runnerapi.RolloutSpec) error
	ControlRollout(taskRunID uuid.UUID, action runnerapi.RolloutAction) error
	StopRunRollouts(runID uuid.UUID)
}

// RolloutCoordinator implements RolloutDriver and the rollout package's sinks.
// taskByID resolves a taskRunID back to its task name/row for phase writes;
// the callbacks come from the run service to avoid an import cycle.
type RolloutCoordinator struct {
	poller *rollout.Poller

	snapshotStore RolloutSnapshotStore
	// finishTask marks the release task Succeeded/Failed and re-enters advance.
	finishTask func(taskRunID uuid.UUID, phase runnerapi.RolloutPhase, message string) error
	// candidates is the run service's discovery query (set after construction
	// via SetCandidateSource because of the service→driver→service cycle).
	candidates func(ctx context.Context) ([]RolloutCandidate, error)

	// runTasks tracks taskRunIDs per run so a cancelled run can stop its canaries.
	runTasksMu sync.Mutex
	runTasks   map[uuid.UUID]map[uuid.UUID]struct{}
}

// NewRolloutCoordinator builds the coordinator. The injected functions keep
// it decoupled from concrete repositories (unit-testable) while the poller
// owns all target I/O.
func NewRolloutCoordinator(
	factory rollout.ClientFactory,
	snapshotStore RolloutSnapshotStore,
	finishTask func(uuid.UUID, runnerapi.RolloutPhase, string) error,
	interval time.Duration,
	gate func() bool,
) *RolloutCoordinator {
	c := &RolloutCoordinator{
		snapshotStore: snapshotStore,
		finishTask:    finishTask,
		runTasks:      map[uuid.UUID]map[uuid.UUID]struct{}{},
	}
	c.poller = rollout.NewPoller(factory, c, c, interval, gate)
	return c
}

// SetCandidateSource wires the run service's discovery query into the poller.
// Must be called before Run; nil leaves the poller in explicit-start mode.
func (c *RolloutCoordinator) SetCandidateSource(fn func(ctx context.Context) ([]RolloutCandidate, error)) {
	c.candidates = fn
	c.poller.SetDiscoverer(c)
}

// trackRun indexes taskRunID under runID so StopRunRollouts can find every
// canary of a cancelled run. Both the explicit StartRollout path and the
// discovery path go through here.
func (c *RolloutCoordinator) trackRun(runID, taskRunID uuid.UUID) {
	c.runTasksMu.Lock()
	if c.runTasks[runID] == nil {
		c.runTasks[runID] = map[uuid.UUID]struct{}{}
	}
	c.runTasks[runID][taskRunID] = struct{}{}
	c.runTasksMu.Unlock()
}

// DiscoverRollouts implements rollout.Discoverer: hand the run service's
// candidates straight through, translating the type so the rollout package
// stays free of run-layer imports. Every candidate is indexed under its run
// before the poller decides whether to start it, so a cancel that races the
// discovery tick still finds the task.
func (c *RolloutCoordinator) DiscoverRollouts(ctx context.Context) ([]rollout.RolloutCandidate, error) {
	if c.candidates == nil {
		return nil, nil
	}
	in, err := c.candidates(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]rollout.RolloutCandidate, 0, len(in))
	for _, rc := range in {
		c.trackRun(rc.RunID, rc.TaskRunID)
		out = append(out, rollout.RolloutCandidate{
			RunID: rc.RunID, TaskRunID: rc.TaskRunID, EnvironmentID: rc.EnvironmentID,
			Namespace: rc.Namespace, Spec: rc.Spec, Restore: rc.Restore,
		})
	}
	return out, nil
}

// SetOwner identifies this replica in rollout_runs.owner_pod_ip so the
// poller's cross-replica ownership check (hub#120a) is active. livePeers is
// the coordination layer's view of heartbeating replicas; it lets the new
// master take over a row whose owner died instead of being locked out.
func (c *RolloutCoordinator) SetOwner(podIP string, livePeers func() []string) {
	c.poller.SetOwner(podIP, livePeers)
}

// Run starts the poller tick loop. Call on the goroutine that should own it.
func (c *RolloutCoordinator) Run(ctx context.Context) { c.poller.Run(ctx) }

// StartRollout registers a canary rollout with the poller. spec comes from the
// trigger-time payload's Release task Canary sub-spec. Only tests and
// legacy callers use this directly; in production the master's discovery
// tick registers every candidate.
func (c *RolloutCoordinator) StartRollout(runID, taskRunID, environmentID uuid.UUID, namespace string, spec runnerapi.RolloutSpec) error {
	if namespace == "" {
		namespace = "default"
	}
	if err := c.poller.Start(taskRunID, environmentID, namespace, spec); err != nil {
		return err
	}
	c.trackRun(runID, taskRunID)
	return nil
}

// ControlRollout maps the wire action onto the controller action.
func (c *RolloutCoordinator) ControlRollout(taskRunID uuid.UUID, action runnerapi.RolloutAction) error {
	var a rollout.ControlAction
	switch action {
	case runnerapi.RolloutActionPause:
		a = rollout.ControlPause
	case runnerapi.RolloutActionPromote:
		a = rollout.ControlPromote
	case runnerapi.RolloutActionRollback:
		a = rollout.ControlRollback
	default:
		return fmt.Errorf("unknown rollout action %q", action)
	}
	return c.poller.Control(context.Background(), taskRunID, a)
}

// StopRunRollouts stops every active rollout belonging to a run. The poller
// tracks by taskRunID, so resolve them through the injected lookup.
func (c *RolloutCoordinator) StopRunRollouts(runID uuid.UUID) {
	c.runTasksMu.Lock()
	ids := make([]uuid.UUID, 0, len(c.runTasks[runID]))
	for id := range c.runTasks[runID] {
		ids = append(ids, id)
	}
	delete(c.runTasks, runID)
	c.runTasksMu.Unlock()
	set := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	c.poller.StopWhere(func(id uuid.UUID) bool {
		_, ok := set[id]
		return ok
	})
}

// SaveRolloutSnapshot implements rollout.SnapshotSink. Every decision-state
// field is projected so the rollout_runs row is a complete restore point
// after a master failover (hub#120).
func (c *RolloutCoordinator) SaveRolloutSnapshot(taskRunID uuid.UUID, s rollout.Snapshot) error {
	if c.snapshotStore == nil {
		return nil
	}
	summary := runnerapi.RolloutStatusSummary{
		Phase:               s.Phase,
		CurrentStepIndex:    int(s.CurrentStepIndex),
		CurrentWeight:       int(s.CurrentWeight),
		Message:             s.Message,
		ConsecutiveFailures: int(s.ConsecutiveFails),
		OperatorPaused:      s.OperatorPaused,
		PauseStartTime:      s.PauseStartTime,
		PauseStepIndex:      int(s.PauseStepIndex),
	}
	return c.snapshotStore.UpsertSnapshot(taskRunID, summary, time.Now())
}

// ClaimOwnership implements rollout.OwnershipStore on top of the snapshot
// store (hub#120a).
func (c *RolloutCoordinator) ClaimOwnership(taskRunID uuid.UUID, podIP string, livePeers []string) (bool, error) {
	os, ok := c.snapshotStore.(interface {
		ClaimOwnership(uuid.UUID, string, []string) (bool, error)
	})
	if !ok {
		return true, nil // no ownership backend: behave as before
	}
	return os.ClaimOwnership(taskRunID, podIP, livePeers)
}

// OwnerPodIPs implements rollout.OwnershipStore.
func (c *RolloutCoordinator) OwnerPodIPs(taskRunIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	os, ok := c.snapshotStore.(interface {
		ListSnapshotsByTaskRunIDs([]uuid.UUID) ([]models.RolloutSnapshot, error)
	})
	if !ok {
		return nil, nil
	}
	rows, err := os.ListSnapshotsByTaskRunIDs(taskRunIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]string, len(rows))
	for _, r := range rows {
		out[r.TaskRunID] = r.OwnerPodIP
	}
	return out, nil
}

// RolloutFinished implements rollout.ResultSink: a healthy/rolled-back canary
// completes the release task; failed/degraded fails it.
func (c *RolloutCoordinator) RolloutFinished(taskRunID uuid.UUID, r rollout.Result) error {
	// Drop the run→task index entry so a later cancel does not try to stop an
	// already-retired rollout.
	c.runTasksMu.Lock()
	for runID, tasks := range c.runTasks {
		delete(tasks, taskRunID)
		if len(tasks) == 0 {
			delete(c.runTasks, runID)
		}
	}
	c.runTasksMu.Unlock()
	if c.finishTask == nil {
		return nil
	}
	return c.finishTask(taskRunID, r.Phase, r.Message)
}
