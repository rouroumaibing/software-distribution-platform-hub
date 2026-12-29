package rollout

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/kubernetes"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// SnapshotSink persists one rollout tick to the hub table (rollout_runs).
// Narrow interface so the poller is testable without a database.
type SnapshotSink interface {
	SaveRolloutSnapshot(taskRunID uuid.UUID, s Snapshot) error
}

// ResultSink is called when a rollout reaches a terminal phase. The run
// service maps it onto the release task's phase so the orchestrator advances.
type ResultSink interface {
	RolloutFinished(taskRunID uuid.UUID, r Result) error
}

// ClientFactory builds a TargetClient from a target's kubeconfig. Kept as a
// func so tests can inject a fake without a real cluster.
type ClientFactory func(environmentID uuid.UUID) (TargetClient, error)

// Poller owns one Controller per active rollout and ticks them on a single
// goroutine. The hub starts it only on the master replica (coordGate), so
// there is exactly one decision-maker per rollout — no cross-replica CAS
// needed for the in-memory state (the same pattern as the executor sweep).
type Poller struct {
	mu        sync.Mutex
	entries   map[uuid.UUID]*entry
	factory   ClientFactory
	snapshots SnapshotSink
	results   ResultSink
	interval  time.Duration
	gate      func() bool
}

type entry struct {
	controller *Controller
	client     TargetClient
	next       time.Time
}

// NewPoller builds a poller. interval is the fallback tick; each Controller
// may request a shorter/longer requeue from the canary engine. gate (when
// non-nil) must return true for the instance to tick (master replica only).
func NewPoller(factory ClientFactory, snapshots SnapshotSink, results ResultSink, interval time.Duration, gate func() bool) *Poller {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &Poller{
		entries:   map[uuid.UUID]*entry{},
		factory:   factory,
		snapshots: snapshots,
		results:   results,
		interval:  interval,
		gate:      gate,
	}
}

// Start adds or replaces a rollout under taskRunID. spec comes from the
// trigger-time payload. Repeated Start is idempotent for the same task.
func (p *Poller) Start(taskRunID, environmentID uuid.UUID, namespace string, spec runnerapi.RolloutSpec) error {
	client, err := p.factory(environmentID)
	if err != nil {
		return err
	}
	ctrl := NewController(namespace, spec, client,
		func(s Snapshot) {
			if p.snapshots != nil {
				_ = p.snapshots.SaveRolloutSnapshot(taskRunID, s)
			}
		},
		func(r Result) {
			if p.results != nil {
				_ = p.results.RolloutFinished(taskRunID, r)
			}
			p.remove(taskRunID)
		})
	p.mu.Lock()
	p.entries[taskRunID] = &entry{controller: ctrl, client: client, next: time.Now()}
	p.mu.Unlock()
	return nil
}

// Control routes an operator command to a live rollout.
func (p *Poller) Control(ctx context.Context, taskRunID uuid.UUID, action ControlAction) error {
	p.mu.Lock()
	e := p.entries[taskRunID]
	p.mu.Unlock()
	if e == nil {
		return errNoActiveRollout(taskRunID)
	}
	return e.controller.Control(ctx, action)
}

// Stop retires a rollout (e.g. run cancelled).
func (p *Poller) Stop(taskRunID uuid.UUID) {
	p.remove(taskRunID)
}

// StopWhere retires every rollout whose taskRunID satisfies keep=false. The
// coordinator uses it to stop all canaries of a cancelled run.
func (p *Poller) StopWhere(shouldStop func(taskRunID uuid.UUID) bool) {
	p.mu.Lock()
	var ids []uuid.UUID
	for id := range p.entries {
		if shouldStop(id) {
			ids = append(ids, id)
		}
	}
	p.mu.Unlock()
	for _, id := range ids {
		p.remove(id)
	}
}

func (p *Poller) remove(taskRunID uuid.UUID) {
	p.mu.Lock()
	delete(p.entries, taskRunID)
	p.mu.Unlock()
}

// Run ticks due rollouts until ctx is cancelled. Each tick is serialized
// through the Controller itself (single goroutine), so no per-entry lock.
func (p *Poller) Run(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if p.gate != nil && !p.gate() {
				continue
			}
			p.tick(ctx)
		}
	}
}

// tick advances every entry whose next deadline has passed. It snapshots the
// due entries first so a terminal callback (which removes the entry) cannot
// mutate the map while iterating.
func (p *Poller) tick(ctx context.Context) {
	p.mu.Lock()
	now := time.Now()
	type due struct {
		id uuid.UUID
		e  *entry
	}
	var dues []due
	for id, e := range p.entries {
		if !now.Before(e.next) {
			dues = append(dues, due{id, e})
		}
	}
	p.mu.Unlock()

	for _, d := range dues {
		requeue, err := d.e.controller.Advance(ctx)
		if err != nil {
			// Transient observe/apply failure: retry after the fallback tick,
			// never advance the step on a failed I/O.
			d.e.next = time.Now().Add(p.interval)
			continue
		}
		if requeue <= 0 {
			requeue = p.interval
		}
		p.mu.Lock()
		d.e.next = time.Now().Add(requeue)
		p.mu.Unlock()
	}
}

// Len reports the number of active rollouts (used by tests and health).
func (p *Poller) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// NewClientFactoryFromClientset is a convenience factory for a single target,
// used by tests and by hub wiring that already resolved the kubeconfig.
func NewClientFactoryFromClientset(cs kubernetes.Interface) ClientFactory {
	return func(uuid.UUID) (TargetClient, error) { return NewKubeTargetClientFor(cs), nil }
}

func errNoActiveRollout(id uuid.UUID) error {
	return &noActiveRolloutError{id: id}
}

type noActiveRolloutError struct{ id uuid.UUID }

func (e *noActiveRolloutError) Error() string {
	return "no active rollout for task " + e.id.String()
}
