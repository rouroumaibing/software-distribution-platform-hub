package rollout

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/kubernetes"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// SnapshotSink persists one rollout tick to the hub table (rollout_runs).
// Narrow interface so the poller is testable without a database.
type SnapshotSink interface {
	SaveRolloutSnapshot(taskRunID uuid.UUID, s Snapshot) error
}

// OwnershipStore is the optional persistence surface the poller uses to
// enforce one Controller per rollout across replicas (hub#120a). Discovered
// by type assertion on the SnapshotSink so fakes that only implement
// SaveRolloutSnapshot keep compiling.
type OwnershipStore interface {
	// ClaimOwnership reports whether this replica may drive the rollout.
	// livePeers are the PodIPs of every hub replica that is currently
	// heartbeating; an owner not in that set is a dead replica whose row
	// may be taken over.
	ClaimOwnership(taskRunID uuid.UUID, podIP string, livePeers []string) (bool, error)
	// OwnerPodIPs returns the current owner of each task that has a row.
	OwnerPodIPs(taskRunIDs []uuid.UUID) (map[uuid.UUID]string, error)
}

// ResultSink is called when a rollout reaches a terminal phase. The run
// service maps it onto the release task's phase so the orchestrator advances.
type ResultSink interface {
	RolloutFinished(taskRunID uuid.UUID, r Result) error
}

// ClientFactory builds a TargetClient from a target's kubeconfig. Kept as a
// func so tests can inject a fake without a real cluster.
type ClientFactory func(environmentID uuid.UUID) (TargetClient, error)

// Discoverer lists Release tasks that should have a live Controller. The
// master tick calls it before advancing: any candidate without a local entry
// is registered. Because only the master ticks, the local entries map is the
// cluster truth — this is what makes hub#119's "one Controller per rollout"
// hold without a cross-replica lock, and what lets a new master pick up every
// in-flight rollout after a failover.
type Discoverer interface {
	DiscoverRollouts(ctx context.Context) ([]RolloutCandidate, error)
}

// RolloutCandidate is one rollout the poller may need to start. Restore is
// nil for a fresh rollout and non-nil when the candidate already has a
// non-terminal rollout_runs row (hub#120).
type RolloutCandidate struct {
	RunID, TaskRunID, EnvironmentID uuid.UUID
	Namespace                       string
	Spec                            runnerapi.RolloutSpec
	Restore                         *Restore
}

// Poller owns one Controller per active rollout and ticks them on a single
// goroutine. The hub starts it only on the master replica (coordGate), so
// there is exactly one decision-maker per rollout — no cross-replica CAS
// needed for the in-memory state (the same pattern as the executor sweep).
// Controller registration is ALSO master-only (hub#119): candidates come from
// the database via Discoverer on each tick, never from the status callback.
//
// The lease gate alone leaves a small window where a stale master (paused
// past the TTL, then resumed) and the new master both pass the gate for up
// to one tick (hub#120a). Registration therefore also claims the row in
// rollout_runs via OwnershipStore; the loser gets false and does not
// register. Every tick re-checks ownership so a Controller whose row was
// taken over retires itself instead of racing the new owner.
type Poller struct {
	mu         sync.Mutex
	entries    map[uuid.UUID]*entry
	factory    ClientFactory
	snapshots  SnapshotSink
	results    ResultSink
	interval   time.Duration
	gate       func() bool
	discoverer Discoverer
	// owner identifies this replica in rollout_runs.owner_pod_ip. Empty
	// disables the ownership check (tests, single-instance mode).
	owner string
	// livePeers lists the PodIPs of every hub replica that is currently
	// heartbeating. Nil = no peer information, so only an empty or own
	// owner can be claimed (a dead predecessor's row would block takeover).
	livePeers func() []string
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

// SetOwner enables the cross-replica ownership check (hub#120a). podIP is
// this replica's identity in rollout_runs.owner_pod_ip; the snapshots sink
// must implement OwnershipStore for the check to take effect. livePeers is
// optional but required for takeover after a master failover: without it a
// dead master's PodIP on the row would block the new master forever.
func (p *Poller) SetOwner(podIP string, livePeers func() []string) {
	p.owner = podIP
	p.livePeers = livePeers
}

// SetDiscoverer injects the candidate source. Nil (the default) keeps the
// poller in explicit-start mode, which is what the tests use.
func (p *Poller) SetDiscoverer(d Discoverer) { p.discoverer = d }

// Start registers a rollout under taskRunID unless one is already live.
// spec comes from the trigger-time payload. Unlike the pre-#119 behaviour it
// does NOT replace an existing entry: discovery calls Start every tick for
// every candidate, and replacing would reset the Controller's step clock.
// Cancel / rerun go through Stop, which is the only retire path.
func (p *Poller) Start(taskRunID, environmentID uuid.UUID, namespace string, spec runnerapi.RolloutSpec) error {
	return p.startWith(taskRunID, environmentID, namespace, spec, nil)
}

// startWith is Start plus a restore state (hub#120). When an owner identity
// is configured the row is claimed first; losing the claim means another
// replica already drives this rollout and nothing is registered.
func (p *Poller) startWith(taskRunID, environmentID uuid.UUID, namespace string, spec runnerapi.RolloutSpec, restore *Restore) error {
	p.mu.Lock()
	if _, live := p.entries[taskRunID]; live {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()
	if p.owner != "" {
		if os, ok := p.snapshots.(OwnershipStore); ok {
			var peers []string
			if p.livePeers != nil {
				peers = p.livePeers()
			}
			claimed, err := os.ClaimOwnership(taskRunID, p.owner, peers)
			if err != nil {
				return fmt.Errorf("claim rollout ownership: %w", err)
			}
			if !claimed {
				return nil
			}
		}
	}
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
		}, restore)
	// Re-check under the lock: the claim + factory above ran unlocked, and a
	// concurrent Start for the same task must not install a second Controller.
	p.mu.Lock()
	if _, live := p.entries[taskRunID]; live {
		p.mu.Unlock()
		return nil
	}
	p.entries[taskRunID] = &entry{controller: ctrl, client: client, next: time.Now()}
	p.mu.Unlock()
	return nil
}

// entry returns the live entry for taskRunID, or nil.
func (p *Poller) entry(taskRunID uuid.UUID) *entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.entries[taskRunID]
}

// discover registers a Controller for every candidate that has none. Errors
// from the source are logged and retried next tick; a candidate whose
// kubeconfig cannot be resolved is skipped the same way (the environment may
// not be ready yet) and will be re-attempted.
func (p *Poller) discover(ctx context.Context) {
	if p.discoverer == nil {
		return
	}
	cands, err := p.discoverer.DiscoverRollouts(ctx)
	if err != nil {
		applog.Warnf("rollout: discover candidates: %v", err)
		return
	}
	for _, c := range cands {
		if p.entry(c.TaskRunID) != nil {
			continue
		}
		if err := p.startWith(c.TaskRunID, c.EnvironmentID, c.Namespace, c.Spec, c.Restore); err != nil {
			applog.Warnf("rollout: start discovered task %s: %v", c.TaskRunID, err)
			continue
		}
		if p.entry(c.TaskRunID) == nil {
			// Lost the ownership claim: another replica drives this rollout.
			continue
		}
		applog.Infof("rollout: discovered and started task %s run %s workload %s", c.TaskRunID, c.RunID, c.Spec.WorkloadRef)
	}
}

// retireUnowned removes entries whose rollout_runs owner is no longer this
// replica (hub#120a). Called before each tick so a Controller that lost its
// row to the real master stops applying weights instead of racing it.
func (p *Poller) retireUnowned() {
	if p.owner == "" {
		return
	}
	os, ok := p.snapshots.(OwnershipStore)
	if !ok {
		return
	}
	p.mu.Lock()
	ids := make([]uuid.UUID, 0, len(p.entries))
	for id := range p.entries {
		ids = append(ids, id)
	}
	p.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	owners, err := os.OwnerPodIPs(ids)
	if err != nil {
		applog.Warnf("rollout: ownership check: %v", err)
		return
	}
	for id, owner := range owners {
		if owner != "" && owner != p.owner {
			applog.Infof("rollout: retiring task %s: owner is %s, not %s", id, owner, p.owner)
			p.remove(id)
		}
	}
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
			p.discover(ctx)
			p.retireUnowned()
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
