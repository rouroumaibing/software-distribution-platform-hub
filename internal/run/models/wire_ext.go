package models

import (
	v1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// This file holds hub-only extensions to the wire protocol types in
// internal/runner/exec/api/v1. Everything here is a hub-internal state or a
// hub-side validation rule that the exec body never observes, so it does not
// belong in the shared protocol package.

// PipelineRunPendingQueue is the O-41 queued state: the run was created but
// its dispatch job is held because the pipeline's concurrency policy is queue
// and capacity was full. It is neither active nor terminal; a background sweep
// promotes it to v1.PipelineRunPending (releasing the held job) once an active
// run of the same pipeline finishes. The exec body never sees this phase —
// promotion happens before delivery.
const PipelineRunPendingQueue = v1.PipelineRunPhase("PendingQueue")

// ValidTaskType reports whether t is one of the task types declared by the
// wire protocol. It is the single whitelist for hub-side write validation: the
// API layer rejects any other value instead of persisting a string the
// runtime would treat as a Build.
func ValidTaskType(t v1.PipelineTaskType) bool {
	switch t {
	case v1.TaskTypeBuild, v1.TaskTypeRelease, v1.TaskTypeApproval, v1.TaskTypeTest:
		return true
	}
	return false
}
