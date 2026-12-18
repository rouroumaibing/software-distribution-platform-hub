package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestRolloutRunPatchBinder_DropsIdentityKeys is the end-to-end proof that
// PUT /releases/:id can no longer mass-assign: the body carries taskRunId
// and id, and the binder leaves the patch without them because the patch
// type has no such field. (Before the whitelist, the JSON was bound straight
// onto models.RolloutRun and both keys were overwritten.)
func TestRolloutRunPatchBinder_DropsIdentityKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"taskRunId":"11111111-1111-1111-1111-111111111111","id":"22222222-2222-2222-2222-222222222222","workloadRef":"deploy/patched","currentWeight":50}`
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPut, "/api/v1/releases/x", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")

	var patch rolloutRunPatch
	if err := c.ShouldBindJSON(&patch); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if patch.WorkloadRef == nil || *patch.WorkloadRef != "deploy/patched" {
		t.Fatalf("whitelisted workloadRef must bind, got %+v", patch.WorkloadRef)
	}
	if patch.CurrentWeight == nil || *patch.CurrentWeight != 50 {
		t.Fatalf("whitelisted currentWeight must bind, got %+v", patch.CurrentWeight)
	}

	// Re-marshal the patch: whatever survived binding is what ApplyPatch sees.
	out, _ := json.Marshal(patch)
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	for _, k := range []string{"taskRunId", "id", "pipelineRunId"} {
		if _, present := got[k]; present {
			t.Fatalf("identity key %q must not survive the whitelist binder, patch=%s", k, out)
		}
	}
}

// TestRolloutRunPatchBinder_AbsentVsZero: an omitted key leaves a nil pointer
// (keep stored value); an explicit zero binds as a non-nil pointer to zero.
func TestRolloutRunPatchBinder_AbsentVsZero(t *testing.T) {
	gin.SetMode(gin.TestMode)
	bind := func(body string) rolloutRunPatch {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		var p rolloutRunPatch
		if err := c.ShouldBindJSON(&p); err != nil {
			t.Fatalf("bind %s: %v", body, err)
		}
		return p
	}
	if p := bind(`{}`); p.CurrentWeight != nil {
		t.Fatalf("absent field must stay nil, got %+v", p.CurrentWeight)
	}
	if p := bind(`{"currentWeight":0}`); p.CurrentWeight == nil || *p.CurrentWeight != 0 {
		t.Fatalf("explicit zero must bind as non-nil zero, got %+v", p.CurrentWeight)
	}
}
