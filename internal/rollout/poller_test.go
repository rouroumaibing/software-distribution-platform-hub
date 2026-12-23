package rollout

import (
	"context"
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
