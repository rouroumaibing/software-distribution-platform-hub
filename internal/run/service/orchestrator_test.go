package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// threeTaskSpec is a linear DAG: build -> approve -> release. It mirrors the
// contract golden and exercises every state-machine branch.
func threeTaskSpec() *runnerapi.PipelineRunSpec {
	return &runnerapi.PipelineRunSpec{Tasks: []runnerapi.PipelineTaskSpec{
		{Name: "build", Type: runnerapi.TaskTypeBuild},
		{Name: "approve", Type: runnerapi.TaskTypeApproval, DependsOn: []string{"build"}},
		{Name: "release", Type: runnerapi.TaskTypeRelease, DependsOn: []string{"approve"}},
	}}
}

func pendingTasks(spec *runnerapi.PipelineRunSpec) []TaskState {
	out := make([]TaskState, 0, len(spec.Tasks))
	for _, t := range spec.Tasks {
		out = append(out, TaskState{Name: t.Name, Type: t.Type, DependsOn: t.DependsOn, Phase: runnerapi.TaskRunPending})
	}
	return out
}

func setPhase(tasks []TaskState, name string, phase runnerapi.TaskRunPhase) {
	for i := range tasks {
		if tasks[i].Name == name {
			tasks[i].Phase = phase
			return
		}
	}
}

func TestDecideFirstSegmentRunsBuildOnly(t *testing.T) {
	spec := threeTaskSpec()
	d := Decide(spec, pendingTasks(spec))
	require.Equal(t, ActionLaunch, d.Action)
	assert.Equal(t, []string{"build"}, d.LaunchTasks, "approval gate must not be launched in the first segment")
	assert.Empty(t, d.ResumeFrom)
}

func TestDecideDependenciesGateReleaseUntilApprovalSucceeded(t *testing.T) {
	spec := threeTaskSpec()
	tasks := pendingTasks(spec)
	setPhase(tasks, "build", runnerapi.TaskRunSucceeded)

	// Build done, approval pending -> park at the gate, no Job (reaper invariant).
	d := Decide(spec, tasks)
	assert.Equal(t, ActionWaitApproval, d.Action)
	assert.Equal(t, "approve", d.TaskName)
	assert.Equal(t, []string{"build"}, d.ResumeFrom)
}

func TestDecideApprovedSkipsCompletedAndLaunchesDownstream(t *testing.T) {
	spec := threeTaskSpec()
	tasks := pendingTasks(spec)
	setPhase(tasks, "build", runnerapi.TaskRunSucceeded)
	for i := range tasks {
		if tasks[i].Name == "approve" {
			tasks[i].ApprovalDecided = true
			tasks[i].Approved = true
		}
	}

	d := Decide(spec, tasks)
	require.Equal(t, ActionLaunch, d.Action)
	assert.Equal(t, []string{"release"}, d.LaunchTasks)
	assert.ElementsMatch(t, []string{"build", "approve"}, d.ResumeFrom,
		"approved gate counts as completed so the resume Job never re-runs build")
}

func TestDecideRejectedApprovalTerminatesWholeRun(t *testing.T) {
	spec := threeTaskSpec()
	tasks := pendingTasks(spec)
	setPhase(tasks, "build", runnerapi.TaskRunSucceeded)
	for i := range tasks {
		if tasks[i].Name == "approve" {
			tasks[i].ApprovalDecided = true
			tasks[i].Approved = false
		}
	}

	d := Decide(spec, tasks)
	assert.Equal(t, ActionReject, d.Action, "ruling A: rejection is terminal for the whole run")
	assert.Equal(t, "approve", d.TaskName)
	assert.Empty(t, d.LaunchTasks, "no downstream task may be enqueued after rejection")
}

func TestDecideRetryWithinBudgetSkipsCompleted(t *testing.T) {
	spec := threeTaskSpec()
	tasks := pendingTasks(spec)
	setPhase(tasks, "build", runnerapi.TaskRunSucceeded)
	setPhase(tasks, "approve", runnerapi.TaskRunSucceeded)
	for i := range tasks {
		if tasks[i].Name == "release" {
			tasks[i].Phase = runnerapi.TaskRunFailed
			tasks[i].RetryCount = 1
			tasks[i].MaxRetries = 3
		}
	}

	d := Decide(spec, tasks)
	assert.Equal(t, ActionRetry, d.Action)
	assert.Equal(t, "release", d.TaskName)
	assert.ElementsMatch(t, []string{"build", "approve"}, d.ResumeFrom)
}

func TestDecideRetryExhaustedFailsRun(t *testing.T) {
	spec := threeTaskSpec()
	tasks := pendingTasks(spec)
	for i := range tasks {
		if tasks[i].Name == "release" {
			tasks[i].Phase = runnerapi.TaskRunFailed
			tasks[i].RetryCount = 3
			tasks[i].MaxRetries = 3
		}
	}
	// build/approve are Pending but their failure ancestor is release? No:
	// release depends on approve; here build is Pending and approves Pending.
	// Make them Succeeded so the only failing node is release.
	setPhase(tasks, "build", runnerapi.TaskRunSucceeded)
	setPhase(tasks, "approve", runnerapi.TaskRunSucceeded)

	d := Decide(spec, tasks)
	assert.Equal(t, ActionFail, d.Action)
	assert.Equal(t, "release", d.TaskName)
}

func TestDecideInFlightSegmentWaits(t *testing.T) {
	spec := threeTaskSpec()
	tasks := pendingTasks(spec)
	setPhase(tasks, "build", runnerapi.TaskRunRunning)

	d := Decide(spec, tasks)
	assert.Equal(t, ActionWaitInflight, d.Action, "must not re-launch while a segment Job is running")
}

func TestDecideAllSucceeded(t *testing.T) {
	spec := threeTaskSpec()
	tasks := pendingTasks(spec)
	for i := range tasks {
		tasks[i].Phase = runnerapi.TaskRunSucceeded
	}
	d := Decide(spec, tasks)
	assert.Equal(t, ActionSucceed, d.Action)
}

func TestDecideOutOfOrderRefluxTerminalIsAbsorbing(t *testing.T) {
	spec := threeTaskSpec()
	// A late frame where all tasks already terminal-succeeded: even if a stale
	// Pending were reintroduced by a duplicate frame, Succeed wins only when
	// every node is Succeeded. Here approve is Failed/exhausted -> fail wins.
	tasks := pendingTasks(spec)
	setPhase(tasks, "build", runnerapi.TaskRunSucceeded)
	for i := range tasks {
		if tasks[i].Name == "approve" {
			tasks[i].Phase = runnerapi.TaskRunFailed
			tasks[i].RetryCount = 2
			tasks[i].MaxRetries = 2
		}
	}
	d := Decide(spec, tasks)
	assert.Equal(t, ActionFail, d.Action, "exhausted failure is absorbing over downstream Pending nodes")
}
