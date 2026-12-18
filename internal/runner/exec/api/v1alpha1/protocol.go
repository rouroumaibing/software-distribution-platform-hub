package v1alpha1

import "encoding/json"

// MessageType distinguishes the message shapes exchanged between the hub and
// an exec Job over the HTTPS callback channel. It lives in the shared
// api/v1alpha1 package (not in either binary's internal connector) so both
// sides agree on exactly one wire format.
type MessageType string

// Wire constants fall in two groups. The live kinds (apply_pipeline_run,
// status_update, log_chunk, segment_done) have producers and consumers on the
// exec path. The rest are retired: their producers and consumers were removed
// with the long-connection agent model (hub issue #38). They stay declared so
// the wire-type parity check (go run ./hack/protocol-contract) keeps the full
// enum, and so persisted enum strings keep decoding. Do not build on them.
const (
	// Hub -> exec Job
	MessageApplyPipelineRun MessageType = "apply_pipeline_run"
	// MessageApproveTask, MessageRerunTask, MessageCancelPipelineRun and
	// MessageRolloutControl were the five control commands that used to ride
	// the dispatch queue; control commands are now hub-local state machine
	// transitions (advance()) and never ride this queue.
	MessageApproveTask       MessageType = "approve_task"
	MessageRerunTask         MessageType = "rerun_task"
	MessageCancelPipelineRun MessageType = "cancel_pipeline_run"
	MessageRolloutControl    MessageType = "rollout_control"
	// MessageNotifyJobs was the lightweight "work is waiting" ping of the
	// claim era. The exec path has no long connection to ping.
	MessageNotifyJobs MessageType = "notify_jobs"
	// MessageAgentOp and MessageCredential* belonged to the retired agent
	// access model (agent_op ledger, per-target gateway credential rotation).
	MessageAgentOp          MessageType = "agent_op"
	MessageCredentialRotate MessageType = "credential_rotate"

	// exec Job -> Hub
	MessageStatusUpdate MessageType = "status_update"
	MessageLogChunk     MessageType = "log_chunk"
	// MessageSegmentDone marks the end of one hub-enqueued execution segment.
	MessageSegmentDone MessageType = "segment_done"
	// Retired: liveness of the long connection; the exec path reports
	// completion via segment_done instead.
	MessageHeartbeat MessageType = "heartbeat"
	// Retired with the agent access model.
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
