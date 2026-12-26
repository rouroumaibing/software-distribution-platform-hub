package executor

import (
	"context"
	"errors"
	"testing"

	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// fakeCapacity is a CapacitySource stand-in: n is what it reports, err is
// what it fails with. hub#106 tests pin the three ways a round reacts to it.
type fakeCapacity struct {
	n   int
	err error
}

func (f *fakeCapacity) ExecCapacity() (int, error) { return f.n, f.err }

func newExecutorWithCapacity(active int64, pending int, src CapacitySource) (*Executor, *fakeDriver) {
	rows := make([]runmodels.DispatchJob, 0, pending)
	for i := 0; i < pending; i++ {
		rows = append(rows, execJob(nil))
	}
	store := newFakeStore(rows...)
	store.active = active
	driver := &fakeDriver{}
	// Deploy-time Concurrency is deliberately 5 so a test can tell "the
	// source won" from "the env default won".
	e := NewExecutor(store, &fakeResolver{}, driver, nil, Config{
		Namespace: "sdp-workflow", Image: "runner:dev", CallbackBase: "https://x", Concurrency: 5, Batch: 25,
	})
	e.SetCapacitySource(src)
	return e, driver
}

// The dynamic source overrides the deploy-time Concurrency: env says 5, the
// source says 3, and with 1 already in flight exactly 2 are launched.
func TestRunExecutionRound_CapacitySourceOverridesEnv(t *testing.T) {
	e, driver := newExecutorWithCapacity(1, 10, &fakeCapacity{n: 3})

	n, err := e.RunExecutionRound(context.Background())
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	if n != 2 || len(driver.launched) != 2 {
		t.Fatalf("capacity 3 with 1 active must launch exactly 2, got n=%d launched=%v", n, driver.launched)
	}
}

// Raising the limit above the env value is honoured too: the env default is
// a floor-of-last-resort, never a ceiling.
func TestRunExecutionRound_CapacitySourceCanRaiseAboveEnv(t *testing.T) {
	e, driver := newExecutorWithCapacity(4, 10, &fakeCapacity{n: 9})

	n, err := e.RunExecutionRound(context.Background())
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	if n != 5 || len(driver.launched) != 5 {
		t.Fatalf("capacity 9 with 4 active must launch exactly 5 (env 5 is not a ceiling), got n=%d launched=%v", n, driver.launched)
	}
}

// Lowering the limit below the number already in flight launches nothing —
// and nothing is terminated: the reclaim path is the terminal callback, not
// this gate.
func TestRunExecutionRound_CapacityLoweredBelowInflightLaunchesNothing(t *testing.T) {
	e, driver := newExecutorWithCapacity(6, 10, &fakeCapacity{n: 2})

	n, err := e.RunExecutionRound(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("limit 2 with 6 active must launch nothing: n=%d err=%v", n, err)
	}
	if len(driver.launched) != 0 || len(driver.deleted) != 0 {
		t.Fatalf("lowering the limit must neither launch nor terminate: launched=%v deleted=%v", driver.launched, driver.deleted)
	}
}

// A failing source is treated like a failing active count: the round
// returns the error and claims nothing. The two reads hit the same
// database, so "skip this round" is the honest outcome — never "guess".
func TestRunExecutionRound_CapacitySourceErrorSkipsRound(t *testing.T) {
	e, driver := newExecutorWithCapacity(0, 10, &fakeCapacity{err: errors.New("db down")})

	n, err := e.RunExecutionRound(context.Background())
	if err == nil || n != 0 {
		t.Fatalf("a failing capacity source must fail the round without launching: n=%d err=%v", n, err)
	}
	if len(driver.launched) != 0 {
		t.Fatalf("nothing may be launched on a capacity read error, got %v", driver.launched)
	}
}

// A source that reports a non-positive limit is broken, not "paused
// forever": the round errors instead of wedging the executor.
func TestRunExecutionRound_NonPositiveCapacityIsAnError(t *testing.T) {
	e, _ := newExecutorWithCapacity(0, 10, &fakeCapacity{n: 0})

	if _, err := e.RunExecutionRound(context.Background()); err == nil {
		t.Fatal("a non-positive capacity must be reported as an error")
	}
}

// Without a source the executor keeps its deploy-time behaviour — this is
// the upgrade path for a hub that has never saved a capacity.
func TestRunExecutionRound_NoCapacitySourceUsesEnv(t *testing.T) {
	e, driver := newExecutorWithCapacity(4, 10, nil)
	e.SetCapacitySource(nil)

	n, err := e.RunExecutionRound(context.Background())
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	if n != 1 || len(driver.launched) != 1 {
		t.Fatalf("env concurrency 5 with 4 active must launch exactly 1, got n=%d launched=%v", n, driver.launched)
	}
}
