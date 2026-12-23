package v1

import "encoding/json"

// MessageType distinguishes the message shapes exchanged between the hub and
// an exec Job over the HTTPS callback channel. It lives in the shared
// api/v1 package (not in either binary's internal connector) so both
// sides agree on exactly one wire format.
type MessageType string

// Wire constants fall in two groups. The live kinds (apply_pipeline_run,
// status_update, log_chunk, segment_done) have producers and consumers on the
// exec path. Every other kind is retired: no producer or consumer exists, and
// the constant is declared only so the persisted enum string keeps decoding.
// Do not build on a retired kind.
const (
	// Hub -> exec Job
	MessageApplyPipelineRun MessageType = "apply_pipeline_run"

	// Retired Hub -> exec Job kinds. Control commands are hub-local state
	// machine transitions (advance()) and do not ride the dispatch queue;
	// notify_jobs is a long-connection ping the exec path has no use for;
	// agent_op / credential_rotate belong to the agent access model
	// (agent_op ledger, per-target gateway credential rotation).
	MessageApproveTask       MessageType = "approve_task"
	MessageRerunTask         MessageType = "rerun_task"
	MessageCancelPipelineRun MessageType = "cancel_pipeline_run"
	MessageRolloutControl    MessageType = "rollout_control"
	MessageNotifyJobs        MessageType = "notify_jobs"
	MessageAgentOp           MessageType = "agent_op"
	MessageCredentialRotate  MessageType = "credential_rotate"

	// exec Job -> Hub
	MessageStatusUpdate MessageType = "status_update"
	MessageLogChunk     MessageType = "log_chunk"
	// MessageSegmentDone marks the end of one hub-enqueued execution segment.
	MessageSegmentDone MessageType = "segment_done"

	// Retired exec Job -> Hub kinds. The exec path reports completion via
	// segment_done, so there is no long-connection heartbeat; the agent
	// op/info and credential ack frames belong to the agent access model.
	MessageHeartbeat     MessageType = "heartbeat"
	MessageCredentialAck MessageType = "credential_ack"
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
