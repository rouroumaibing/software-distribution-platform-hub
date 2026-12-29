package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// StatusUpdatePayload is sent Runner -> Hub over MessageStatusUpdate. It
// carries the live phase of a PipelineRun plus a per-task progress summary,
// so the hub can keep its pipeline_runs / task_runs history rows in sync
// without the runner shipping raw CRD objects over the wire.
type StatusUpdatePayload struct {
	// EnvironmentID identifies the environment the run deploys to (hub#117:
	// environments are the sole integration unit; the retired targetID field
	// is gone). Hub-owned: the hub overwrites whatever the container claims.
	EnvironmentID        string                 `json:"environmentId"`
	PipelineRunName      string                 `json:"pipelineRunName"`
	PipelineRunNamespace string                 `json:"pipelineRunNamespace"`
	Phase                PipelineRunPhase       `json:"phase"`
	Message              string                 `json:"message,omitempty"`
	StartTime            *metav1.Time           `json:"startTime,omitempty"`
	CompletionTime       *metav1.Time           `json:"completionTime,omitempty"`
	Tasks                []TaskRunStatusSummary `json:"tasks,omitempty"`
	// DispatchJobID identifies the segment that produced this frame (the
	// dispatch_jobs row the hub launched this exec container for). A rerun
	// or redispatch retires the previous segment and enqueues a new one; the
	// hub compares this field against the run's latest apply dispatch row and
	// discards a frame from a superseded segment before it can write onto the
	// revived run. Empty on frames from a container without the env
	// (unit fixtures); the hub then skips the gate.
	DispatchJobID string `json:"dispatchJobId,omitempty"`
	// RunnerVersion is the exec binary's build identity (ldflags-injected
	// main.runnerVersion, SemVer.stamp), self-reported by the container on
	// every status frame. It is the only version source for the target row:
	// the hub launches an image tag but cannot know which binary actually
	// ran, so the container's own report is authoritative. Optional so a
	// frame without it (old image, unit fixture) still applies.
	RunnerVersion string `json:"runnerVersion,omitempty"`
}

// LogChunkPayload is sent Runner -> Hub over MessageLogChunk. Live logs are
// streamed per chunk rather than archived; the hub stores them for display.
type LogChunkPayload struct {
	EnvironmentID   string `json:"environmentId"`
	PipelineRunName string `json:"pipelineRunName"`
	TaskName        string `json:"taskName,omitempty"`
	Stream          string `json:"stream,omitempty"` // "stdout" | "stderr"
	Chunk           string `json:"chunk"`
}

// ApplyPipelineRunPayload is the Hub -> exec Job input. The hub stores it on
// the dispatch_jobs row and mounts it into the Job Secret as payload.json,
// which the exec binary reads at startup (execmode loadConn). Name/Namespace
// identify the PipelineRun CR the
// Runner must create in its own cluster; they MUST match the Hub's
// pipeline_runs row (CRName / CRNamespace) so the status updates the Runner
// streams back route to the correct run on the Hub side. Spec is the fully
// resolved DAG to execute.
type ApplyPipelineRunPayload struct {
	Name      string          `json:"name"`
	Namespace string          `json:"namespace"`
	Spec      PipelineRunSpec `json:"spec"`
	// RunID is the hub-side pipeline_runs row ID (UUID). Carried through
	// PipelineRun/TaskRun CRs into the job env (SDP_RUN_ID) so task scripts
	// can stream artifacts to PUT /api/v1/runs/{runId}/artifacts/{name}.
	RunID string `json:"runID,omitempty"`
	// RunToken is the per-run short-lived bearer token (SDP_RUN_TOKEN,
	// runner-auth.md §3): minted hub-side at dispatch, delivered over this
	// already-authenticated frame, injected into Job pods as an env var.
	// The hub's artifact signing endpoints authorize it against the run's
	// declared key set; a terminal run kills it regardless of exp.
	RunToken string `json:"runToken,omitempty"`
	// PublishVersion is the hub-side pipeline/publish version this run was
	// triggered from. It's an optional, immutable marker captured by the
	// ApplyHandler as a snapshot annotation so the exact stage/task
	// definitions that produced this run are reconstructable later
	// (see C-03 — "trigger-time snapshot 固化").
	PublishVersion string `json:"publishVersion,omitempty"`
	// ResumeFrom lists tasks already Succeeded in earlier segments. The exec
	// segment coordinator seeds them as done and skips their execution.
	ResumeFrom []string `json:"resumeFrom,omitempty"`
}

// RolloutAction is the operator command the hub applies to a rollout
// through its own state machine (run/service RolloutCoordinator).
type RolloutAction string

const (
	RolloutActionPause    RolloutAction = "pause"    // hold the rollout at the current weight
	RolloutActionPromote  RolloutAction = "promote"  // resume / advance past the current step
	RolloutActionRollback RolloutAction = "rollback" // revert to 0% canary weight and abort
)
