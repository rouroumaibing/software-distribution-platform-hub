package handler

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
)

// beginSSE writes the SSE response headers and reports whether the response
// writer supports flushing. When false the caller has already responded with
// an error and must stop.
func beginSSE(c *gin.Context) bool {
	if _, ok := c.Writer.(http.Flusher); !ok {
		return false
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	return true
}

// newSSEWriter returns a func that marshals the payload and writes one SSE
// event, flushing after each. It returns false when the client connection is
// gone and the stream must stop. A marshal failure drops the event but keeps
// the stream alive (丢事件保活, same rule as StreamLogs).
func newSSEWriter(c *gin.Context) func(event string, payload any) bool {
	flusher := c.Writer.(http.Flusher)
	return func(event string, payload any) bool {
		raw, err := json.Marshal(payload)
		if err != nil {
			return true
		}
		if _, err := c.Writer.WriteString("event: " + event + "\ndata: " + string(raw) + "\n\n"); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
}
