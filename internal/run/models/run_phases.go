package models

import (
	v1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// Two phase sets are used across hub for "is this run still live", and
// they deliberately differ by one element:
//
//   - Active: the run occupies capacity (concurrency quota, delete
//     protection, cancellable, rerun-hostable). PendingQueue is excluded
//     because a queued run holds no slot — counting it would deadlock the
//     promotion sweep that frees a slot by finishing an active run.
//   - Non-terminal: every phase the status reflux or a CAS transition may
//     move the run out of. Includes PendingQueue so a queued run can still
//     be advanced (promoted, timed out, cancelled through setRunPhase).
//
// Both are built from the protocol constants so a renamed enum fails to
// compile instead of silently drifting.

// ActiveRunPhases is the capacity-bearing phase set.
func ActiveRunPhases() []v1.PipelineRunPhase {
	return []v1.PipelineRunPhase{
		v1.PipelineRunPending,
		v1.PipelineRunRunning,
		v1.PipelineRunWaitingApproval,
	}
}

// NonTerminalRunPhases is ActiveRunPhases plus PendingQueue.
func NonTerminalRunPhases() []v1.PipelineRunPhase {
	return append([]v1.PipelineRunPhase{PipelineRunPendingQueue}, ActiveRunPhases()...)
}

// ActiveRunPhaseStrings is ActiveRunPhases in the string form the run
// repository's IN (...) filters accept.
func ActiveRunPhaseStrings() []string {
	return phaseStrings(ActiveRunPhases())
}

// NonTerminalRunPhaseStrings is NonTerminalRunPhases in string form.
func NonTerminalRunPhaseStrings() []string {
	return phaseStrings(NonTerminalRunPhases())
}

func phaseStrings(in []v1.PipelineRunPhase) []string {
	out := make([]string, len(in))
	for i, p := range in {
		out[i] = string(p)
	}
	return out
}
