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
	// MessageAgentOp is the WS-track agent-operation frame. It is mirrored
	// only to keep the wire-type snapshot faithful until the agent track is
	// removed with the gateway in S5; no exec-track code emits it.
	MessageAgentOp MessageType = "agent_op"
	// MessageCredentialRotate is the per-target gateway credential rotation
	// push (WS-track infrastructure; retired with the gateway in the
	// RUNNER-INHUB ruling-2 follow-up).
	MessageCredentialRotate MessageType = "credential_rotate"

	// Runner -> Hub
	MessageStatusUpdate MessageType = "status_update"
	MessageLogChunk     MessageType = "log_chunk"
	// MessageSegmentDone marks the end of one hub-enqueued execution segment.
	MessageSegmentDone MessageType = "segment_done"
	MessageHeartbeat   MessageType = "heartbeat"
	// MessageCredentialAck confirms the Runner persisted the newest rotated
	// credential (echoes the fingerprint). WS-track infrastructure.
	MessageCredentialAck MessageType = "credential_ack"
	// The following agent-track frames remain in the wire snapshot until S5
	// retires the gateway; the exec-track does not consume them.
	MessageAgentOpStatus MessageType = "agent_op_status"
	MessageAgentOpLog    MessageType = "agent_op_log"
	MessageAgentInfo     MessageType = "agent_info"
)

// Message is the envelope for every frame on the connection: a typed
// discriminant plus an opaque JSON payload decoded by the receiving side
// according to Type.
type Message struct {
	Type    MessageType     `json:"type"`
	Payload json.RawMessage `json:"payload"`
}
