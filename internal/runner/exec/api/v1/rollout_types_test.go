package v1

import "testing"

// TestIsRolloutTerminal pins the single rollout terminal set (#83). Before the
// fix three call sites disagreed: the repository stamped completion_time on
// RollingBack (a transition) and skipped RolledBack / Failed (true end states).
func TestIsRolloutTerminal(t *testing.T) {
	want := map[RolloutPhase]bool{
		RolloutProgressing: false,
		RolloutPaused:      false,
		RolloutRollingBack: false, // transition: must settle to RolledBack first
		RolloutHealthy:     true,
		RolloutDegraded:    true,
		RolloutFailed:      true,
		RolloutRolledBack:  true,
	}
	for _, p := range AllRolloutPhases() {
		if got := IsRolloutTerminal(p); got != want[p] {
			t.Errorf("IsRolloutTerminal(%s) = %v, want %v", p, got, want[p])
		}
	}
	if len(AllRolloutPhases()) != len(want) {
		t.Fatalf("AllRolloutPhases lists %d phases, test table has %d — new phase added without a terminal-set decision", len(AllRolloutPhases()), len(want))
	}
}

func TestRolloutSucceeded(t *testing.T) {
	ok := map[RolloutPhase]bool{RolloutHealthy: true, RolloutRolledBack: true}
	for _, p := range AllRolloutPhases() {
		if got := RolloutSucceeded(p); got != ok[p] {
			t.Errorf("RolloutSucceeded(%s) = %v, want %v", p, got, ok[p])
		}
	}
	// Every succeeded phase must also be terminal, otherwise the release task
	// would be marked Succeeded while the engine keeps ticking.
	for _, p := range AllRolloutPhases() {
		if RolloutSucceeded(p) && !IsRolloutTerminal(p) {
			t.Errorf("%s is RolloutSucceeded but not terminal", p)
		}
	}
}
