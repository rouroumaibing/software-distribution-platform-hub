package executor

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
)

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

// ExecCallbackPath is the machine route (registered on the api group and
// allow-listed in RunTokenScopeGuard + RunnerFlowWhitelist).
const ExecCallbackPath = "/api/v1/runs/:id/exec-callback"

// RefluxSink is the run-service surface the callback needs.
type RefluxSink interface {
	// Get returns the authenticated run row for the token's runID.
	Get(id uuid.UUID) (*models.PipelineRun, error)
	// ApplyStatus / RecordLogChunk are the same sinks the gateway WS track
	// uses — the executor callback is a transport, not a new state machine.
	ApplyStatus(ctx context.Context, targetID uuid.UUID, payload *runnerapi.StatusUpdatePayload) error
	RecordLogChunk(ctx context.Context, targetID uuid.UUID, payload *runnerapi.LogChunkPayload) error
	// Advance re-enters the hub orchestrator after a segment completes.
	Advance(ctx context.Context, runID uuid.UUID) error
}

// CallbackHandler serves POST /api/v1/runs/:id/exec-callback. Terminal frames
// additionally fire onTerminal (wired to Executor.CleanupByRun) so the Job
// and its task-scoped Secret are removed the moment the run ends (§6 资源闭环).
type CallbackHandler struct {
	sink          RefluxSink
	onTerminal    func(ctx context.Context, pipelineRunID uuid.UUID) error
	onSegmentDone func(ctx context.Context, pipelineRunID, dispatchJobID uuid.UUID) (bool, error)
	// onExecVersion records the executor build that reported the frame. It
	// is the only writer of targets.agent_version: the identity is the
	// container's own build stamp, not the image tag the hub configured.
	onExecVersion func(ctx context.Context, targetID uuid.UUID, version string)
}

func NewCallbackHandler(sink RefluxSink, onTerminal func(ctx context.Context, pipelineRunID uuid.UUID) error) *CallbackHandler {
	return &CallbackHandler{sink: sink, onTerminal: onTerminal}
}

// SetExecVersionSink installs the target-row version writer. Wired after
// construction so existing fixtures keep compiling.
func (h *CallbackHandler) SetExecVersionSink(sink func(ctx context.Context, targetID uuid.UUID, version string)) {
	h.onExecVersion = sink
}

// SetSegmentDoneHook installs the segment terminal mark (dispatch row cleanup
// + base Job deletion). Wired after construction to avoid changing every
// existing callback fixture. The bool return says whether this caller won the
// cross-replica CAS and is the only one allowed to advance the run.
func (h *CallbackHandler) SetSegmentDoneHook(hook func(ctx context.Context, pipelineRunID, dispatchJobID uuid.UUID) (bool, error)) {
	h.onSegmentDone = hook
}

// SegmentDoneFrame marks a runner segment Job as finished. The runner sends
// it after its last per-task status frame; the hub then retires the dispatch
// row and re-enters the orchestrator exactly once per segment.
type SegmentDoneFrame struct {
	DispatchJobID string `json:"dispatchJobId"`
	Paused        bool   `json:"paused,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// callbackFrame is the single-endpoint envelope: one frame per call, kind
// discriminates the payload. Both payload shapes reuse the runnerproto wire
// types so the runner-side exec mode speaks the same dialect as the WS track.
type callbackFrame struct {
	Kind    string                         `json:"kind"` // "status" | "log" | "segment"
	Status  *runnerapi.StatusUpdatePayload `json:"status,omitempty"`
	Log     *runnerapi.LogChunkPayload     `json:"log,omitempty"`
	Segment *SegmentDoneFrame              `json:"segment,omitempty"`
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
		// Version is container-owned (the hub cannot know which binary the
		// image tag resolved to), so it is the one field taken as reported.
		// Best-effort: a target-row write failure must not block the run's
		// status write.
		if h.onExecVersion != nil && frame.Status.RunnerVersion != "" {
			h.onExecVersion(c.Request.Context(), run.TargetID, frame.Status.RunnerVersion)
		}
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
	case "segment":
		if frame.Segment == nil || frame.Segment.DispatchJobID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "segment frame requires dispatchJobId"})
			return
		}
		jobID, perr := uuid.Parse(frame.Segment.DispatchJobID)
		if perr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid dispatchJobId"})
			return
		}
		// Only the replica that wins the database CAS may advance. Without
		// this, two pods handling duplicate frames would both enqueue a
		// resume segment and double-execute downstream tasks.
		advance := h.onSegmentDone == nil
		if h.onSegmentDone != nil {
			won, derr := h.onSegmentDone(c.Request.Context(), id, jobID)
			if derr != nil {
				applog.Warnf("executor: segment done hook failed for run %s job %s: %v", id, jobID, derr)
			}
			advance = won && derr == nil
		}
		if advance {
			if aerr := h.sink.Advance(c.Request.Context(), id); aerr != nil {
				applog.Infof("executor: advance after segment for run %s failed: %v", id, aerr)
			}
		}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind must be status, log or segment"})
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
