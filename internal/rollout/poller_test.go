package rollout

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

type recordingSnapshots struct{ snaps []Snapshot }

func (r *recordingSnapshots) SaveRolloutSnapshot(_ uuid.UUID, s Snapshot) error {
	r.snaps = append(r.snaps, s)
	return nil
}

type recordingResults struct{ results []Result }

func (r *recordingResults) RolloutFinished(_ uuid.UUID, res Result) error {
	r.results = append(r.results, res)
	return nil
}

func TestPollerStartTickAndRetire(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	snaps := &recordingSnapshots{}
	results := &recordingResults{}
	p := NewPoller(
		NewClientFactoryFromClientset(nil), // replaced below via direct factory
		snaps, results, time.Millisecond, nil,
	)
	// Inject the fake target through a factory (bypass real clientset).
	p.factory = func(uuid.UUID) (TargetClient, error) { return f, nil }

	taskID, targetID := uuid.New(), uuid.New()
	if err := p.Start(taskID, targetID, "ns", oneStepSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if p.Len() != 1 {
		t.Fatalf("expected 1 active rollout, got %d", p.Len())
	}
	// Advance enough ticks directly (deterministic; no wall-clock ticker).
	// The engine asks for a 1s health requeue each tick, so force the deadline
	// to now before each tick rather than sleeping.
	for i := 0; i < 4; i++ {
		p.mu.Lock()
		for _, e := range p.entries {
			e.next = time.Now().Add(-time.Second)
		}
		p.mu.Unlock()
		p.tick(context.Background())
	}
	if len(results.results) != 1 {
		t.Fatalf("expected one terminal result, got %d", len(results.results))
	}
	if results.results[0].Phase != runnerapi.RolloutHealthy {
		t.Fatalf("expected Healthy, got %s", results.results[0].Phase)
	}
	if p.Len() != 0 {
		t.Fatalf("terminal rollout must be retired, got %d active", p.Len())
	}
	if len(snaps.snaps) == 0 {
		t.Fatal("expected snapshots persisted")
	}
}

func TestPollerControlRoutesToActiveRollout(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{CanaryDesired: 2, CanaryReady: 2, TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	results := &recordingResults{}
	p := NewPoller(nil, nil, results, time.Millisecond, nil)
	p.factory = func(uuid.UUID) (TargetClient, error) { return f, nil }
	taskID := uuid.New()
	if err := p.Start(taskID, uuid.New(), "ns", oneStepSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := p.Control(context.Background(), taskID, ControlPause); err != nil {
		t.Fatalf("pause control: %v", err)
	}
	if err := p.Control(context.Background(), taskID, ControlRollback); err != nil {
		t.Fatalf("rollback control: %v", err)
	}
	p.mu.Lock()
	for _, e := range p.entries {
		e.next = time.Now().Add(-time.Second)
	}
	p.mu.Unlock()
	p.tick(context.Background())
	if len(results.results) != 1 || results.results[0].Phase != runnerapi.RolloutRolledBack {
		t.Fatalf("expected RolledBack after control+settling tick, got %+v", results.results)
	}
}

func TestPollerControlOnUnknownRolloutErrors(t *testing.T) {
	p := NewPoller(nil, nil, nil, time.Millisecond, nil)
	if err := p.Control(context.Background(), uuid.New(), ControlPause); err == nil {
		t.Fatal("expected error controlling a non-existent rollout")
	}
}

func TestPollerGateBlocksTick(t *testing.T) {
	f := &fakeTarget{
		view:           WorkloadView{TotalReplicas: 4},
		reflectApplied: true,
		healthFn:       func(_, _ int32) bool { return true },
	}
	p := NewPoller(nil, nil, nil, time.Millisecond, func() bool { return false })
	p.factory = func(uuid.UUID) (TargetClient, error) { return f, nil }
	if err := p.Start(uuid.New(), uuid.New(), "ns", oneStepSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Run would check the gate; with gate=false no observation happens.
	ctx, cancel := context.WithCancel(context.Background())
	go p.Run(ctx)
	time.Sleep(5 * time.Millisecond)
	cancel()
	if f.observeN != 0 {
		t.Fatalf("standby instance must not tick, observed %d times", f.observeN)
	}
}

// staticDiscoverer returns a fixed candidate list; tests mutate it to model
// the database changing between ticks.
type staticDiscoverer struct {
	cands []RolloutCandidate
	calls int
}

func (s *staticDiscoverer) DiscoverRollouts(context.Context) ([]RolloutCandidate, error) {
	s.calls++
	return s.cands, nil
}

func discoverablePoller(f TargetClient, gate func() bool) *Poller {
	p := NewPoller(nil, &recordingSnapshots{}, &recordingResults{}, time.Millisecond, gate)
	p.factory = func(uuid.UUID) (TargetClient, error) { return f, nil }
	return p
}

// hub#119: a candidate with no live entry is registered exactly once, and
// stays at one entry across repeated ticks (the DB row keeps existing, the
// local entry is what says "already running").
func TestPollerDiscoverRegistersOncePerCandidate(t *testing.T) {
	f := &fakeTarget{view: WorkloadView{TotalReplicas: 4}, healthFn: func(_, _ int32) bool { return true }}
	p := discoverablePoller(f, nil)
	taskID := uuid.New()
	d := &staticDiscoverer{cands: []RolloutCandidate{{
		RunID: uuid.New(), TaskRunID: taskID, EnvironmentID: uuid.New(), Namespace: "ns", Spec: oneStepSpec(),
	}}}
	p.SetDiscoverer(d)

	p.discover(context.Background())
	p.discover(context.Background())
	p.discover(context.Background())

	if p.Len() != 1 {
		t.Fatalf("entries after 3 discover ticks = %d, want exactly 1", p.Len())
	}
	if p.entry(taskID) == nil {
		t.Fatal("the discovered task must have a live entry")
	}
}

// hub#119 failover: a fresh poller (new master, empty entries) picks up
// every in-flight candidate on its first tick — no process-local state
// needs to survive the handover because the database is the source.
func TestPollerDiscoverNewMasterAdoptsInFlight(t *testing.T) {
	f := &fakeTarget{view: WorkloadView{TotalReplicas: 4}, healthFn: func(_, _ int32) bool { return true }}
	old := discoverablePoller(f, nil)
	taskID := uuid.New()
	d := &staticDiscoverer{cands: []RolloutCandidate{{
		RunID: uuid.New(), TaskRunID: taskID, EnvironmentID: uuid.New(), Namespace: "ns", Spec: oneStepSpec(),
	}}}
	old.SetDiscoverer(d)
	old.discover(context.Background())

	// The old master dies; the new one starts with nothing in memory.
	fresh := discoverablePoller(f, nil)
	fresh.SetDiscoverer(d)
	fresh.discover(context.Background())

	if fresh.Len() != 1 || fresh.entry(taskID) == nil {
		t.Fatalf("new master must adopt the in-flight rollout, entries=%d", fresh.Len())
	}
}

// A candidate whose kubeconfig cannot be resolved yet is skipped, not
// cached as failed: the next tick retries it once the environment is ready.
func TestPollerDiscoverRetriesAfterFactoryError(t *testing.T) {
	p := discoverablePoller(&fakeTarget{}, nil)
	taskID := uuid.New()
	d := &staticDiscoverer{cands: []RolloutCandidate{{
		RunID: uuid.New(), TaskRunID: taskID, EnvironmentID: uuid.New(), Namespace: "ns", Spec: oneStepSpec(),
	}}}
	p.SetDiscoverer(d)

	var fail atomic.Bool
	fail.Store(true)
	p.factory = func(uuid.UUID) (TargetClient, error) {
		if fail.Load() {
			return nil, errors.New("kubeconfig not ready")
		}
		return &fakeTarget{}, nil
	}

	p.discover(context.Background())
	if p.Len() != 0 {
		t.Fatalf("a factory failure must not leave a half-built entry, got %d", p.Len())
	}

	fail.Store(false)
	p.discover(context.Background())
	if p.Len() != 1 {
		t.Fatalf("the candidate must be retried on the next tick, entries=%d", p.Len())
	}
}

// ownershipSink is a SnapshotSink that also implements OwnershipStore with
// an in-memory owner table (hub#120a).
type ownershipSink struct {
	recordingSnapshots
	owners map[uuid.UUID]string
}

func (o *ownershipSink) ClaimOwnership(id uuid.UUID, podIP string, livePeers []string) (bool, error) {
	if o.owners == nil {
		o.owners = map[uuid.UUID]string{}
	}
	cur := o.owners[id]
	if cur == "" || cur == podIP {
		o.owners[id] = podIP
		return true, nil
	}
	// Mirror the repository contract exactly. nil peers = no information,
	// so a foreign owner is a rival and the claim is refused. A non-nil set
	// names the live replicas: an owner outside it is a ghost and may be
	// overridden; with no rivals at all (single survivor) any foreign owner
	// is a ghost.
	if livePeers == nil {
		return false, nil
	}
	for _, p := range livePeers {
		if p == cur {
			return false, nil
		}
	}
	o.owners[id] = podIP
	return true, nil
}

func (o *ownershipSink) OwnerPodIPs(ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	for _, id := range ids {
		if v, ok := o.owners[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

// hub#120a: two replicas that both pass the lease gate must not both drive
// the same rollout. The second claim loses and registers nothing; when the
// row's owner then changes, the first replica retires its entry on the next
// ownership sweep instead of racing the new owner.
func TestPollerOwnershipClaimAndRetire(t *testing.T) {
	sink := &ownershipSink{}
	f := &fakeTarget{view: WorkloadView{TotalReplicas: 2}, healthFn: func(_, _ int32) bool { return true }}
	factory := func(uuid.UUID) (TargetClient, error) { return f, nil }

	both := func() []string { return []string{"10.0.0.1", "10.0.0.2"} }
	a := NewPoller(factory, sink, nil, time.Second, nil)
	a.SetOwner("10.0.0.1", both)
	b := NewPoller(factory, sink, nil, time.Second, nil)
	b.SetOwner("10.0.0.2", both)

	taskID, envID := uuid.New(), uuid.New()
	if err := a.Start(taskID, envID, "ns", oneStepSpec()); err != nil {
		t.Fatalf("a start: %v", err)
	}
	if a.Len() != 1 {
		t.Fatalf("a should own the rollout, entries=%d", a.Len())
	}
	if err := b.Start(taskID, envID, "ns", oneStepSpec()); err != nil {
		t.Fatalf("b start must not error on a lost claim: %v", err)
	}
	if b.Len() != 0 {
		t.Fatalf("b must not register after losing the claim, entries=%d", b.Len())
	}

	// The row moves to b (b took over the lease). a's sweep must retire it.
	sink.owners[taskID] = "10.0.0.2"
	a.retireUnowned()
	if a.Len() != 0 {
		t.Fatalf("a must retire an entry it no longer owns, entries=%d", a.Len())
	}
}

// hub#120a: with no owner configured (single-instance mode / tests) the
// ownership check is inert and Start behaves exactly as before.
func TestPollerOwnershipDisabledWithoutOwner(t *testing.T) {
	sink := &ownershipSink{}
	f := &fakeTarget{view: WorkloadView{TotalReplicas: 2}, healthFn: func(_, _ int32) bool { return true }}
	p := NewPoller(func(uuid.UUID) (TargetClient, error) { return f, nil }, sink, nil, time.Second, nil)
	sink.owners = map[uuid.UUID]string{uuid.New(): "someone-else"}
	if err := p.Start(uuid.New(), uuid.New(), "ns", oneStepSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if p.Len() != 1 {
		t.Fatalf("ownership must be inert without SetOwner, entries=%d", p.Len())
	}
}

// hub#120a (e2e-caught): a master that dies leaves its PodIP on the row.
// The new master must be able to take the rollout over — an owner that is
// not among the live peers is a ghost, not a rival. Without livePeers the
// takeover would be blocked forever and the rollout would stall with no
// Controller (observed on kind: step_history frozen after a master restart).
func TestPollerOwnership_TakeoverFromDeadOwner(t *testing.T) {
	sink := &ownershipSink{}
	f := &fakeTarget{view: WorkloadView{TotalReplicas: 2}, healthFn: func(_, _ int32) bool { return true }}
	factory := func(uuid.UUID) (TargetClient, error) { return f, nil }
	taskID, envID := uuid.New(), uuid.New()

	// Old master registered alone, then died.
	old := NewPoller(factory, sink, nil, time.Second, nil)
	old.SetOwner("10.0.0.1", func() []string { return []string{"10.0.0.1"} })
	if err := old.Start(taskID, envID, "ns", oneStepSpec()); err != nil || old.Len() != 1 {
		t.Fatalf("old master start: err=%v entries=%d", err, old.Len())
	}

	// New master comes up; only it is heartbeating now.
	fresh := NewPoller(factory, sink, nil, time.Second, nil)
	fresh.SetOwner("10.0.0.2", func() []string { return []string{"10.0.0.2"} })
	if err := fresh.Start(taskID, envID, "ns", oneStepSpec()); err != nil {
		t.Fatalf("new master start: %v", err)
	}
	if fresh.Len() != 1 {
		t.Fatalf("new master must take over a dead owner's rollout, entries=%d", fresh.Len())
	}
	if got := sink.owners[taskID]; got != "10.0.0.2" {
		t.Fatalf("owner must move to the new master, got %s", got)
	}

	// The dead master's entry (if it somehow resumes) must retire on sweep
	// because the row now names someone else.
	old.retireUnowned()
	if old.Len() != 0 {
		t.Fatalf("old master must retire an entry it lost, entries=%d", old.Len())
	}
}

// hub#120a: without livePeers information a foreign owner is treated as a
// rival and the claim is refused — the conservative side of the trade-off.
func TestPollerOwnership_NoPeerInfoRefusesForeignOwner(t *testing.T) {
	sink := &ownershipSink{owners: map[uuid.UUID]string{}}
	taskID := uuid.New()
	sink.owners[taskID] = "10.0.0.9"
	f := &fakeTarget{view: WorkloadView{TotalReplicas: 2}, healthFn: func(_, _ int32) bool { return true }}
	p := NewPoller(func(uuid.UUID) (TargetClient, error) { return f, nil }, sink, nil, time.Second, nil)
	p.SetOwner("10.0.0.2", nil)
	if err := p.Start(taskID, uuid.New(), "ns", oneStepSpec()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if p.Len() != 0 {
		t.Fatalf("a foreign owner with no peer info must not be overridden, entries=%d", p.Len())
	}
}
