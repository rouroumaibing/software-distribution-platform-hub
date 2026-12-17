package executor

// exec-callback: the HTTPS reflux endpoint execution Job containers call.
// The container authenticates with its per-run token (sdp_run_ prefix,
// runner-auth.md §3) — the same token that authorizes artifact uploads — so
// the callback rides the existing run-token verification chain:
//
//	auth.Middleware (prefix-routed verifier) → RunTokenScopeGuard (path
//	allow-list) → this handler (re-verifies runID match, RUNNER-INHUB §8
//	defense in depth).
//
// The hub NEVER trusts container-reported identity: the run row is loaded
// from the token's runID and every identity field in the frame (targetID /
// pipelineRunName / pipelineRunNamespace) is overwritten from it before the
// reflux sinks run. A container can only ever talk about its own run.

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
)

// ExecCallbackPath is the machine route (registered on the api group and
// allow-listed in RunTokenScopeGuard + RunnerFlowWhitelist).
const ExecCallbackPath = "/api/v1/runs/:id/exec-callback"

// RefluxSink is the run-service surface the callback needs.
type RefluxSink interface {
	// Get returns the authenticated run row for the token's runID.
	Get(id uuid.UUID) (*runmodels.PipelineRun, error)
	// ApplyStatus / RecordLogChunk are the same sinks the gateway WS track
	// uses — the executor callback is a transport, not a new state machine.
	ApplyStatus(ctx context.Context, targetID uuid.UUID, payload *runnerapi.StatusUpdatePayload) error
	RecordLogChunk(ctx context.Context, targetID uuid.UUID, payload *runnerapi.LogChunkPayload) error
}

// CallbackHandler serves POST /api/v1/runs/:id/exec-callback. Terminal frames
// additionally fire onTerminal (wired to Executor.CleanupByRun) so the Job
// and its task-scoped Secret are removed the moment the run ends (§6 资源闭环).
type CallbackHandler struct {
	sink       RefluxSink
	onTerminal func(ctx context.Context, pipelineRunID uuid.UUID) error
}

func NewCallbackHandler(sink RefluxSink, onTerminal func(ctx context.Context, pipelineRunID uuid.UUID) error) *CallbackHandler {
	return &CallbackHandler{sink: sink, onTerminal: onTerminal}
}

// callbackFrame is the single-endpoint envelope: one frame per call, kind
// discriminates the payload. Both payload shapes reuse the runnerproto wire
// types so the runner-side exec mode speaks the same dialect as the WS track.
type callbackFrame struct {
	Kind   string                         `json:"kind"` // "status" | "log"
	Status *runnerapi.StatusUpdatePayload `json:"status,omitempty"`
	Log    *runnerapi.LogChunkPayload     `json:"log,omitempty"`
}

func (h *CallbackHandler) Handle(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "bad run id"})
		return
	}
	// Defense in depth: the scope guard already restricts run tokens to this
	// path; the id must also match the token's own run.
	rt := middleware.CurrentRunToken(c)
	if rt == nil || rt.RunID != id.String() {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "run token does not cover this run"})
		return
	}

	var frame callbackFrame
	if err := c.ShouldBindJSON(&frame); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "bad frame"})
		return
	}

	run, err := h.sink.Get(id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "unknown run"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "run lookup failed"})
		return
	}

	switch frame.Kind {
	case "status":
		if frame.Status == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "status frame requires status payload"})
			return
		}
		// Identity is hub-owned: overwrite whatever the container claimed so
		// the reflux sinks resolve exactly the token's own run row.
		frame.Status.TargetID = run.TargetID.String()
		frame.Status.PipelineRunName = run.CRName
		frame.Status.PipelineRunNamespace = run.CRNamespace
		if err := h.sink.ApplyStatus(c.Request.Context(), run.TargetID, frame.Status); err != nil {
			applog.Infof("executor: callback status sink failed for run %s: %v", id, err)
			c.JSON(http.StatusBadGateway, gin.H{"error": "status apply failed"})
			return
		}
		if isExecTerminal(frame.Status.Phase) && h.onTerminal != nil {
			// Idempotent (missing resources = already cleaned); a failed
			// cleanup still answers 204 — the reaper is the backstop.
			if terr := h.onTerminal(c.Request.Context(), id); terr != nil {
				applog.Infof("executor: terminal cleanup for run %s failed (reaper will retry): %v", id, terr)
			}
		}
	case "log":
		if frame.Log == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "log frame requires log payload"})
			return
		}
		frame.Log.TargetID = run.TargetID.String()
		if err := h.sink.RecordLogChunk(c.Request.Context(), run.TargetID, frame.Log); err != nil {
			applog.Infof("executor: callback log sink failed for run %s: %v", id, err)
			c.JSON(http.StatusBadGateway, gin.H{"error": "log store failed"})
			return
		}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind must be status or log"})
		return
	}
	c.Status(http.StatusNoContent)
}

// isExecTerminal mirrors the run service's terminalRunPhases (the absorbing
// set): executor cleanup fires on exactly the phases the run service treats
// as terminal.
func isExecTerminal(p runnerapi.PipelineRunPhase) bool {
	switch p {
	case runnerapi.PipelineRunSucceeded, runnerapi.PipelineRunFailed,
		runnerapi.PipelineRunCancelled, "Error", "Canceled":
		return true
	}
	return false
}
