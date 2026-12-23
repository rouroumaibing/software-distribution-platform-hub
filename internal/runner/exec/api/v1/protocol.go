package v1

import "encoding/json"

// MessageType distinguishes the message shapes exchanged between the hub and
// an exec Job over the HTTPS callback channel. It lives in the shared
// api/v1 package (not in either binary's internal connector) so both
// sides agree on exactly one wire format.
type MessageType string

// MessageType values the exec Job actually sends over the callback channel.
// Send in internal/runner/exec/execmode/callback.go switches on exactly these;
// any other value is dropped.
const (
	MessageStatusUpdate MessageType = "status_update"
	MessageLogChunk     MessageType = "log_chunk"
	// MessageSegmentDone marks the end of one hub-enqueued execution segment.
	MessageSegmentDone MessageType = "segment_done"
)

// Message is the envelope for every frame on the connection: a typed
// discriminant plus an opaque JSON payload decoded by the receiving side
// according to Type.
type Message struct {
	Type    MessageType     `json:"type"`
	Payload json.RawMessage `json:"payload"`
}
