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

// Run starts the poller tick loop. Call on the goroutine that should own it.
func (c *RolloutCoordinator) Run(ctx context.Context) { c.poller.Run(ctx) }

// StartRollout registers a canary rollout with the poller. spec comes from the
// trigger-time payload's Release task Canary sub-spec.
func (c *RolloutCoordinator) StartRollout(runID, taskRunID, environmentID uuid.UUID, namespace string, spec runnerapi.RolloutSpec) error {
	if namespace == "" {
		namespace = "default"
	}
	if err := c.poller.Start(taskRunID, environmentID, namespace, spec); err != nil {
		return err
	}
	c.runTasksMu.Lock()
	if c.runTasks[runID] == nil {
		c.runTasks[runID] = map[uuid.UUID]struct{}{}
	}
	c.runTasks[runID][taskRunID] = struct{}{}
	c.runTasksMu.Unlock()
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

// SaveRolloutSnapshot implements rollout.SnapshotSink.
func (c *RolloutCoordinator) SaveRolloutSnapshot(taskRunID uuid.UUID, s rollout.Snapshot) error {
	if c.snapshotStore == nil {
		return nil
	}
	summary := runnerapi.RolloutStatusSummary{
		Phase:            s.Phase,
		CurrentStepIndex: int(s.CurrentStepIndex),
		CurrentWeight:    int(s.CurrentWeight),
		Message:          s.Message,
	}
	return c.snapshotStore.UpsertSnapshot(taskRunID, summary, time.Now())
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
