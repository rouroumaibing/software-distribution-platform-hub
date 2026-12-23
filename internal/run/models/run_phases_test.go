package models

import (
	"testing"

	v1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// TestActiveRunPhases pins the capacity-bearing set. Adding a phase here
// changes concurrency quota, delete protection, cancellability and rerun
// admission at once — the test makes that a deliberate edit.
func TestActiveRunPhases(t *testing.T) {
	want := []v1.PipelineRunPhase{
		v1.PipelineRunPending, v1.PipelineRunRunning, v1.PipelineRunWaitingApproval,
	}
	got := ActiveRunPhases()
	if len(got) != len(want) {
		t.Fatalf("ActiveRunPhases = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ActiveRunPhases[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if ActiveRunPhases()[0] == PipelineRunPendingQueue {
		t.Fatal("PendingQueue must not be active: a queued run holds no capacity slot")
	}
}

// TestNonTerminalRunPhases pins NonTerminal = Active + PendingQueue and
// the disjointness from the protocol's terminal phases.
func TestNonTerminalRunPhases(t *testing.T) {
	active := ActiveRunPhaseStrings()
	nonTerminal := NonTerminalRunPhaseStrings()
	if len(nonTerminal) != len(active)+1 {
		t.Fatalf("NonTerminal %v must be exactly Active %v plus PendingQueue", nonTerminal, active)
	}
	found := false
	for _, p := range nonTerminal {
		if p == string(PipelineRunPendingQueue) {
			found = true
		}
	}
	if !found {
		t.Fatalf("NonTerminal %v lacks PendingQueue", nonTerminal)
	}
	terminal := []v1.PipelineRunPhase{
		v1.PipelineRunSucceeded, v1.PipelineRunFailed, v1.PipelineRunCancelled,
	}
	for _, nt := range NonTerminalRunPhases() {
		for _, term := range terminal {
			if nt == term {
				t.Fatalf("phase %q is in both NonTerminal and terminal sets", nt)
			}
		}
	}
}

// TestPhaseStringsFreshSlice guards the helper's contract: callers pass the
// slice into IN (...) filters and some append to it, so a shared backing
// array would let one caller corrupt another.
func TestPhaseStringsFreshSlice(t *testing.T) {
	a := ActiveRunPhaseStrings()
	b := ActiveRunPhaseStrings()
	a[0] = "mutated"
	if b[0] == "mutated" {
		t.Fatal("ActiveRunPhaseStrings must return a fresh slice per call")
	}
}
