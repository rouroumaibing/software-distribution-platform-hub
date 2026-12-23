package service

import (
	"testing"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// TestTerminalAndNonTerminalDisjoint pins the invariant the status reflux
// and setRunPhase rely on: a phase is either absorbing (terminal) or
// transitionable (non-terminal), never both. terminalRunPhases is the
// service-private copy of the protocol's terminal set; NonTerminalRunPhases
// is the models-owned live set every CAS "from" clause reads.
func TestTerminalAndNonTerminalDisjoint(t *testing.T) {
	for _, nt := range models.NonTerminalRunPhaseStrings() {
		for _, term := range terminalRunPhases {
			if nt == term {
				t.Fatalf("phase %q is in both terminalRunPhases and NonTerminalRunPhases", nt)
			}
		}
	}
}

// TestActiveRunPhasesExcludesPendingQueue keeps the O-41 capacity contract
// honest: if PendingQueue ever leaked into the active set, the promotion
// sweep could never free a slot and queued runs would starve.
func TestActiveRunPhasesExcludesPendingQueue(t *testing.T) {
	for _, p := range models.ActiveRunPhaseStrings() {
		if p == string(models.PipelineRunPendingQueue) {
			t.Fatal("PendingQueue must not count as active capacity")
		}
	}
	if activeRunPhasesPlusQueued()[0] != string(models.PipelineRunPendingQueue) {
		t.Fatalf("activeRunPhasesPlusQueued must lead with PendingQueue, got %v", activeRunPhasesPlusQueued())
	}
}
