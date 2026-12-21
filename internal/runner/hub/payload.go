package runner

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// StatusUpdatePayload is sent Runner -> Hub over MessageStatusUpdate. It
// carries the live phase of a PipelineRun plus a per-task progress summary,
// so the hub can keep its pipeline_runs / task_runs history rows in sync
// without the runner shipping raw CRD objects over the wire.
type StatusUpdatePayload struct {
	TargetID             string                 `json:"targetID"`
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
	RunnerVersion string `json:"runnerVersion,omitempty"`
}

// LogChunkPayload is sent Runner -> Hub over MessageLogChunk. Live logs are
// streamed per chunk rather than archived; the hub stores them for display.
type LogChunkPayload struct {
	TargetID        string `json:"targetID"`
	PipelineRunName string `json:"pipelineRunName"`
	TaskName        string `json:"taskName,omitempty"`
	Stream          string `json:"stream,omitempty"` // "stdout" | "stderr"
	Chunk           string `json:"chunk"`
}

// ApplyPipelineRunPayload is the Hub -> Runner envelope carried by
// MessageApplyPipelineRun. Name/Namespace identify the PipelineRun CR the
// Runner must create in its own cluster; they MUST match the Hub's
// pipeline_runs row (CRName / CRNamespace) so the status updates the Runner
// streams back route to the correct run on the Hub side. Spec is the fully
// resolved DAG to execute.
type ApplyPipelineRunPayload struct {
	Name      string          `json:"name"`
	Namespace string          `json:"namespace"`
	Spec      PipelineRunSpec `json:"spec"`
	// RunID is the hub-side pipeline_runs row ID (UUID). The runner threads
	// it through PipelineRun/TaskRun CRs into the job env as SDP_RUN_ID so
	// task scripts can stream artifacts to the run-scoped upload endpoint
	// PUT /api/v1/runs/{runId}/artifacts/{name} — ownership is resolved
	// hub-side from the run row, scripts never carry tenant context.
	RunID string `json:"runID,omitempty"`
	// RunToken is the per-run short-lived bearer token (SDP_RUN_TOKEN,
	// runner-auth.md §3): minted at dispatch, delivered over this
	// already-authenticated WS frame, injected into Job pods by the runner.
	// The artifact signing endpoints authorize it against the run's declared
	// key set; a terminal run kills the token regardless of exp.
	RunToken string `json:"runToken,omitempty"`
	// PublishVersion is the hub-side pipeline/publish version this run was
	// triggered from. It's an optional, immutable marker captured by the
	// ApplyHandler as a snapshot annotation so the exact stage/task
	// definitions that produced this run are reconstructable later.
	PublishVersion string `json:"publishVersion,omitempty"`
	// ResumeFrom lists task names that already reached Succeeded in earlier
	// segments (hub-owned state). The runner marks them done before walking
	// the DAG and never re-executes them, so an approval resume or a retry
	// has no duplicate side effects (PLANS #41 / HUB-CONTROL-PLANE §3.3).
	ResumeFrom []string `json:"resumeFrom,omitempty"`
}

// ApproveTaskPayload is the Hub -> Runner envelope carried by
// MessageApproveTask. It records which human approved/rejected a manual
// approval task; the Runner patches the corresponding TaskRun.Approval status,
// which the PipelineRun controller observes to advance (or fail) the DAG.
type ApproveTaskPayload struct {
	PipelineRunName string `json:"pipelineRunName"`
	TaskName        string `json:"taskName"`
	// Approver is the hub-resolved identity (email/user id) of the person
	// who made this decision; recorded in TaskRun.Status.Approval.ApprovedBy.
	Approver string `json:"approver"`
	// Rejected, when true, fails the PipelineRun immediately.
	Rejected bool `json:"rejected,omitempty"`
}

// RolloutAction is the operator command carried by RolloutControlPayload.
type RolloutAction string

const (
	RolloutActionPause    RolloutAction = "pause"    // hold the rollout at the current weight
	RolloutActionPromote  RolloutAction = "promote"  // resume / advance past the current step
	RolloutActionRollback RolloutAction = "rollback" // revert to 0% canary weight and abort
)

// RolloutControlPayload is the Hub -> Runner envelope carried by
// MessageRolloutControl. It relays an operator's progressive-delivery
// command for a Release-type task's Rollout CR, identified by the owning
// PipelineRun CR name and the task name.
type RolloutControlPayload struct {
	PipelineRunName string        `json:"pipelineRunName"`
	TaskName        string        `json:"taskName"`
	Action          RolloutAction `json:"action"`
	// Operator is the hub-resolved identity of who issued the command;
	// recorded in the Rollout's status message for audit.
	Operator string `json:"operator,omitempty"`
}

// RerunTaskPayload is the Hub -> Runner envelope carried by MessageRerunTask.
// It asks the Runner to reset a single task (and, transitively, every
// downstream task that depends on it) so the DAG picks it up again — without
// re-dispatching the entire PipelineRun.
type RerunTaskPayload struct {
	PipelineRunName string `json:"pipelineRunName"`
	TaskName        string `json:"taskName"`
	// Operator is the hub-resolved identity issuing the rerun (audit only).
	Operator string `json:"operator,omitempty"`
	// RunToken is a freshly minted per-run token for this rerun generation
	// (D6). The hub mints it at rerun acceptance; the runner writes it back
	// to pr.Spec.HubRunToken so rebuilt TaskRuns inherit the new identity
	// instead of the first generation's dead/expiring token. No old-token
	// fallback: the hub fails a rerun whose token cannot be minted, and the
	// runner stamps whatever it is given (an empty token clears the spec).
	RunToken string `json:"runToken,omitempty"`
}

// CancelPipelineRunPayload is the Hub -> Runner envelope carried by
// MessageCancelPipelineRun. It asks the Runner to stop the named PipelineRun.
type CancelPipelineRunPayload struct {
	PipelineRunName string `json:"pipelineRunName"`
	// Namespace is the cluster namespace holding the PipelineRun CR. The Hub
	// knows it from its pipeline_runs row (CRNamespace), so the Runner needs
	// no cluster-wide lookup to resolve the CR.
	Namespace string `json:"namespace"`
	// Operator is the hub-resolved identity issuing the cancel (audit only).
	Operator string `json:"operator,omitempty"`
}

// CredentialRotatePayload is the Hub -> Runner envelope carried by
// MessageCredentialRotate (WS-track infrastructure, RUNNER-INHUB ruling-2
// follow-up). Credential is the plaintext replacement; Fingerprint is the
// sha256 prefix the ack echoes back.
type CredentialRotatePayload struct {
	Credential  string `json:"credential"`
	Fingerprint string `json:"fingerprint"`
}

// CredentialAckPayload is the Runner -> Hub envelope carried by
// MessageCredentialAck: confirmation that the newest rotated credential was
// persisted, letting the hub clear the grace column.
type CredentialAckPayload struct {
	Fingerprint string `json:"fingerprint"`
}
