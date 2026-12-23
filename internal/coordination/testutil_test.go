package coordination

import (
	"encoding/json"
	"errors"
	"testing"
)

// errTestConsume marks a ref the fake consumer must fail.
var errTestConsume = errors.New("test consume failure")

// decodeReportResponse parses a 200 report body.
func decodeReportResponse(t *testing.T, body string) ReportResponse {
	t.Helper()
	var resp ReportResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode report response %q: %v", body, err)
	}
	return resp
}
