package runnerproto

import "encoding/json"

// MessageType distinguishes the small set of message shapes exchanged over
// the Hub-Spoke long connection. It lives in the shared api/v1alpha1
// package (not in either binary's internal connector) so the Hub and the
// Runner agree on exactly one wire format.
type MessageType string

const (
	// Hub -> Runner
	MessageApplyPipelineRun MessageType = "apply_pipeline_run"
	MessageApproveTask      MessageType = "approve_task"
	// MessageRerunTask asks the Runner to re-run a single failed/pending task
	// (and its downstream dependents) without re-dispatching the whole run.
	MessageRerunTask MessageType = "rerun_task"
	// MessageCancelPipelineRun asks the Runner to stop a running PipelineRun.
	MessageCancelPipelineRun MessageType = "cancel_pipeline_run"
	// MessageRolloutControl relays an operator's pause/promote/rollback
	// command for a Release task's Rollout CR.
	MessageRolloutControl MessageType = "rollout_control"
	// MessageNotifyJobs is the lightweight "work is waiting" ping (§2.6
	// target state): the job payloads live in dispatch_jobs (shared PG) and
	// are pulled via POST {gateway path}/claims — this frame carries no data
	// and is safe to lose (the claim poller bounds the resulting delay).
	MessageNotifyJobs MessageType = "notify_jobs"
	// MessageAgentOp dispatches one agent operation to the Runner.
	MessageAgentOp MessageType = "agent_op"
	// MessageCredentialRotate is the per-target gateway credential rotation
	// frame: the hub mints a fresh credential, swaps it into the targets row
	// (previous value parked in credential_prev as the grace column) and
	// pushes it over this already-authenticated frame. The Runner persists it
	// and answers with MessageCredentialAck; the hub clears the grace column
	// only on a matching fingerprint. Losing the frame is recoverable — the
	// next reconnect authenticates against the grace column and the rotation
	// repeats (RUNNER-ENROLL-ONLY-2026-12-16 §1).
	MessageCredentialRotate MessageType = "credential_rotate"

	// Runner -> Hub
	MessageStatusUpdate MessageType = "status_update"
	MessageLogChunk     MessageType = "log_chunk"
	MessageHeartbeat    MessageType = "heartbeat"
	// MessageCredentialAck confirms the Runner persisted the newest rotated
	// credential; Fingerprint echoes the hash prefix of the applied value so
	// a stale/late ack can never clear the wrong grace column entry.
	MessageCredentialAck MessageType = "credential_ack"
	// MessageAgentOpStatus reports a lifecycle transition of a dispatched op.
	MessageAgentOpStatus MessageType = "agent_op_status"
	// MessageAgentOpLog streams one output chunk produced by an agent op.
	MessageAgentOpLog MessageType = "agent_op_log"
	// MessageAgentInfo is the one-shot identity frame the Runner sends on
	// every (re)connect.
	MessageAgentInfo MessageType = "agent_info"
)

// Message is the envelope for every frame on the connection: a typed
// discriminant plus an opaque JSON payload decoded by the receiving side
// according to Type.
type Message struct {
	Type    MessageType     `json:"type"`
	Payload json.RawMessage `json:"payload"`
}
