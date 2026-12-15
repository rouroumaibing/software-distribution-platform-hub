package service

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"
)

// TestEnqueueDispatchCarriesRunToken (runner-auth.md §3): when a minter is
// wired, enqueueDispatch must mint a per-run token into the payload; without
// a minter (legacy/test wiring) the payload ships without one.
func TestEnqueueDispatchCarriesRunToken(t *testing.T) {
	minter := runtoken.NewMinter([]byte("test-secret"), 0)
	disp := &fakeDispatcher{}
	store := newFakeDispatchStore()
	svc := newTestService(disp, store)
	svc.SetRunTokenMinter(minter)

	runID := uuid.New()
	if err := svc.enqueueDispatch(runID, uuid.New(), samplePayload()); err != nil {
		t.Fatalf("enqueueDispatch: %v", err)
	}
	job := store.mustGet(t, store.order[0])
	var payload runnerapi.ApplyPipelineRunPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if !strings.HasPrefix(payload.RunToken, runtoken.Prefix) {
		t.Fatalf("payload.RunToken = %q, want %q-prefixed token", payload.RunToken, runtoken.Prefix)
	}
	// Token must verify back to this run.
	claims, err := minter.Verify(payload.RunToken, time.Now())
	if err != nil {
		t.Fatalf("verify minted token: %v", err)
	}
	if claims.RunID != runID.String() {
		t.Fatalf("token runID = %q, want %q", claims.RunID, runID)
	}

	// No minter wired: token field stays empty (legacy scope path).
	store2 := newFakeDispatchStore()
	svc2 := newTestService(disp, store2)
	if err := svc2.enqueueDispatch(runID, uuid.New(), samplePayload()); err != nil {
		t.Fatalf("enqueueDispatch (no minter): %v", err)
	}
	job2 := store2.mustGet(t, store2.order[0])
	var payload2 runnerapi.ApplyPipelineRunPayload
	_ = json.Unmarshal(job2.Payload, &payload2)
	if payload2.RunToken != "" {
		t.Fatalf("no-minter payload must not carry a token, got %q", payload2.RunToken)
	}
}
