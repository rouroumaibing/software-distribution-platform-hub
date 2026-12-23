package service

// Orchestrator is the hub-side run-state machine for the in-hub executor
// (HUB-CONTROL-PLANE §3.3/§5.1). It replaces the runner controller's DAG
// scheduling. The order is NOT recomputed here — it is the front-end
// statically resolved order carried in spec.Tasks / DependsOn; the
// orchestrator only decides, from the current task_runs phases, which tasks
// are runnable, whether the run is parked at an approval gate, and whether it
// reached a terminal phase.
//
// It is a PURE decider: it reads an immutable snapshot and returns one
// Decision; all side effects (enqueue a segment Job, flip the run phase,
// terminate Jobs) are executed by the callers (ApplyStatus / control entry
// points). Keeping it side-effect-free makes the whole state machine testable
// without Postgres and lets the approval / retry / terminal branches be
// verified independently of the runner segment executor (S4).

import (
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// TaskState is the orchestrator's read model of one seeded task_run row plus
// its (optional) approval decision. The hub seeds one row per DAG node at
// trigger time and ApplyStatus refluxes phases into it, so this snapshot is
// the single source of truth for scheduling decisions.
type TaskState struct {
	Name       string
	Type       runnerapi.PipelineTaskType
	DependsOn  []string
	Phase      runnerapi.TaskRunPhase
	RetryCount int
	MaxRetries int32
	// ApprovalDecided / Approved are only meaningful for Approval tasks.
	// The hub derives them from pipeline_approvals (the audit source of truth).
	ApprovalDecided bool
	Approved        bool
}

// DecisionAction discriminates what the caller must do next.
type DecisionAction string

const (
	// ActionLaunch: enqueue one execution Job for LaunchTasks (the segment
	// between approval gates). ResumeFrom lists already-Succeeded tasks so the
	// runner skips them — no repeated side effects on resume/retry.
	ActionLaunch DecisionAction = "launch"
	// ActionWaitApproval: the run is parked at an approval gate with no
	// decision yet. No Job may run in this state (the reaper invariant).
	ActionWaitApproval DecisionAction = "wait-approval"
	// ActionWaitInflight: a segment Job is still executing; do not launch
	// anything until its callback frame lands.
	ActionWaitInflight DecisionAction = "wait-inflight"
	// ActionApproved: an approval task was approved; the caller marks it
	// Succeeded (no Job) and re-decides to launch the downstream segment.
	ActionApproved DecisionAction = "approved"
	// ActionReject: an approval was rejected — the whole run terminates Failed
	// (ruling A / STORY AC-04), no downstream task runs.
	ActionReject DecisionAction = "reject"
	// ActionRetry: a task failed within its retry budget; the caller re-enqueues
	// a resume Job, skipping already-Succeeded tasks.
	ActionRetry DecisionAction = "retry"
	// ActionFail: a task failed with retries exhausted (or a deadlock with no
	// runnable task and no gate) — the run terminates Failed.
	ActionFail DecisionAction = "fail"
	// ActionSucceed: every task reached Succeeded — the run is done.
	ActionSucceed DecisionAction = "succeed"
)

// Decision is the orchestrator's single output.
type Decision struct {
	Action DecisionAction
	// LaunchTasks are the task names to execute in this segment, in spec
	// declaration order (no re-sort).
	LaunchTasks []string
	// ResumeFrom is the set of already-Succeeded task names; a resumed or
	// retried segment skips them.
	ResumeFrom []string
	// TaskName is the subject task for approval / reject / retry / fail.
	TaskName string
	// Reason is a short audit note.
	Reason string
}

// Decide computes the next state-machine decision from a task snapshot. It
// never mutates its input and never touches persistence.
//
// Ordering (ruling 1): tasks are walked in spec declaration order; a task is
// runnable iff all DependsOn tasks are Succeeded and it is still Pending.
// Approval tasks produce no Job: when one becomes the frontier it parks the
// run until the hub-side decision exists, then either advances (approved) or
// terminates the run (rejected).
func Decide(spec *runnerapi.PipelineRunSpec, states []TaskState) Decision {
	if spec == nil || len(spec.Tasks) == 0 {
		return Decision{Action: ActionSucceed, Reason: "empty DAG"}
	}
	byName := make(map[string]TaskState, len(states))
	for _, s := range states {
		byName[s.Name] = s
	}

	// Approval decisions live in pipeline_approvals, which the caller reads
	// into ApprovalDecided/Approved. An approved gate is LOGICALLY Succeeded
	// even before the reflux writes that phase (the approval node runs no Job):
	// normalize it so downstream DependsOn checks see the gate as satisfied.
	// A rejected gate is deliberately NOT normalized — it stays a Pending
	// frontier and is caught below as ActionReject (ruling A: terminal fail).
	for name, s := range byName {
		if s.Type == runnerapi.TaskTypeApproval && s.ApprovalDecided && s.Approved &&
			s.Phase != runnerapi.TaskRunSucceeded {
			s.Phase = runnerapi.TaskRunSucceeded
			byName[name] = s
		}
	}

	// Absorbing success: every node Succeeded.
	allDone := true
	for _, t := range spec.Tasks {
		if s, ok := byName[t.Name]; !ok || s.Phase != runnerapi.TaskRunSucceeded {
			allDone = false
			break
		}
	}
	if allDone {
		return Decision{Action: ActionSucceed, Reason: "all tasks succeeded"}
	}

	var runnable, completed []string
	var retryCandidate *TaskState
	var failCandidate *TaskState

	for _, t := range spec.Tasks {
		s, ok := byName[t.Name]
		if !ok {
			continue // defensive: trigger seeds every DAG node
		}
		switch s.Phase {
		case runnerapi.TaskRunSucceeded:
			completed = append(completed, t.Name)
			continue
		case runnerapi.TaskRunRunning:
			// A segment is in flight — wait for its callback, never re-launch.
			return Decision{Action: ActionWaitInflight, ResumeFrom: completed, TaskName: t.Name, Reason: "segment in flight"}
		case runnerapi.TaskRunFailed:
			if s.RetryCount < int(s.MaxRetries) {
				c := s
				retryCandidate = &c
			} else {
				c := s
				failCandidate = &c
			}
			continue
		case runnerapi.TaskRunSkipped:
			continue
		}
		// Pending task: check declared dependencies.
		if !depsSucceeded(t.DependsOn, byName) {
			continue
		}
		if t.Type == runnerapi.TaskTypeApproval {
			if !s.ApprovalDecided {
				return Decision{Action: ActionWaitApproval, TaskName: t.Name, ResumeFrom: completed, Reason: "awaiting approval decision"}
			}
			if !s.Approved {
				return Decision{Action: ActionReject, TaskName: t.Name, ResumeFrom: completed, Reason: "approval rejected"}
			}
			// Approved approval nodes are not executed: count them as done and
			// let downstream tasks become runnable in the same decision.
			completed = append(completed, t.Name)
			continue
		}
		runnable = append(runnable, t.Name)
	}

	// Rejection and exhausted retries terminate the whole run (no partial
	// failure semantics), ahead of launching anything else.
	if failCandidate != nil {
		return Decision{Action: ActionFail, TaskName: failCandidate.Name, ResumeFrom: completed, Reason: "task failed, retries exhausted"}
	}
	if rejected := firstRejected(spec, byName); rejected != "" {
		return Decision{Action: ActionReject, TaskName: rejected, ResumeFrom: completed, Reason: "approval rejected"}
	}
	if retryCandidate != nil {
		return Decision{Action: ActionRetry, TaskName: retryCandidate.Name, ResumeFrom: completed, Reason: "retry task within budget"}
	}
	if len(runnable) > 0 {
		return Decision{Action: ActionLaunch, LaunchTasks: runnable, ResumeFrom: completed, Reason: "launch ready segment"}
	}
	// No runnable task, no gate returned above, not all done: every remaining
	// node is blocked on a failed/skipped ancestor. Treat as failed rather than
	// spin forever.
	return Decision{Action: ActionFail, ResumeFrom: completed, Reason: "deadlock: no runnable task"}
}

// depsSucceeded reports whether every upstream task reached Succeeded.
func depsSucceeded(deps []string, byName map[string]TaskState) bool {
	for _, d := range deps {
		s, ok := byName[d]
		if !ok || s.Phase != runnerapi.TaskRunSucceeded {
			return false
		}
	}
	return true
}

// firstRejected finds the first decided-rejected approval in spec order. An
// approval that was rejected has its Decision surfaced even when its phase is
// still Pending (the caller has not written the terminal phase yet).
func firstRejected(spec *runnerapi.PipelineRunSpec, byName map[string]TaskState) string {
	for _, t := range spec.Tasks {
		if t.Type != runnerapi.TaskTypeApproval {
			continue
		}
		if s, ok := byName[t.Name]; ok && s.ApprovalDecided && !s.Approved {
			return t.Name
		}
	}
	return ""
}
