package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

type fakeSink struct {
	run      *runmodels.PipelineRun
	status   []*runnerapi.StatusUpdatePayload
	logs     []*runnerapi.LogChunkPayload
	advances int
}

func (f *fakeSink) Get(id uuid.UUID) (*runmodels.PipelineRun, error) {
	if f.run == nil || f.run.ID != id {
		return nil, gorm.ErrRecordNotFound
	}
	return f.run, nil
}

func (f *fakeSink) ApplyStatus(_ context.Context, _ uuid.UUID, p *runnerapi.StatusUpdatePayload) error {
	f.status = append(f.status, p)
	return nil
}

func (f *fakeSink) RecordLogChunk(_ context.Context, _ uuid.UUID, p *runnerapi.LogChunkPayload) error {
	f.logs = append(f.logs, p)
	return nil
}

func (f *fakeSink) Advance(_ context.Context, _ uuid.UUID) error {
	f.advances++
	return nil
}

func postFrame(t *testing.T, h *CallbackHandler, runID, tokenRunID, body string, terminal *int) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/v1/runs/:id/exec-callback", func(c *gin.Context) {
		if tokenRunID != "" {
			middleware.InjectRunToken(c, middleware.RunTokenIdentity{RunID: tokenRunID})
		}
		h.Handle(c)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+runID+"/exec-callback", strBody(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func strBody(s string) io.Reader { return strings.NewReader(s) }

func TestCallback_StatusFrameIdentityOverwritten(t *testing.T) {
	runID := uuid.New()
	envID := uuid.New()
	sink := &fakeSink{run: &runmodels.PipelineRun{
		ID: runID, EnvironmentID: envID, CRName: "pr-hub-owned", CRNamespace: "ns-hub",
	}}
	cleaned := 0
	h := NewCallbackHandler(sink, func(context.Context, uuid.UUID) error { cleaned++; return nil })

	body := `{"kind":"status","status":{"environmentId":"spoofed-env","pipelineRunName":"spoofed-cr","pipelineRunNamespace":"spoofed-ns","phase":"Succeeded","message":"done"}}`
	w := postFrame(t, h, runID.String(), runID.String(), body, nil)
	require.Equal(t, http.StatusNoContent, w.Code)
	require.Len(t, sink.status, 1)
	// Identity fields must come from the authenticated run row, not the frame.
	require.Equal(t, envID.String(), sink.status[0].EnvironmentID)
	require.Equal(t, "pr-hub-owned", sink.status[0].PipelineRunName)
	require.Equal(t, "ns-hub", sink.status[0].PipelineRunNamespace)
	require.Equal(t, 1, cleaned, "terminal frame triggers job cleanup")
}

func TestCallback_TokenMismatchRejected(t *testing.T) {
	runID := uuid.New()
	sink := &fakeSink{run: &runmodels.PipelineRun{ID: runID, EnvironmentID: uuid.New()}}
	h := NewCallbackHandler(sink, nil)
	body := `{"kind":"status","status":{"phase":"Running"}}`
	w := postFrame(t, h, runID.String(), uuid.New().String(), body, nil)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Empty(t, sink.status)
}

func TestCallback_NoTokenRejected(t *testing.T) {
	runID := uuid.New()
	h := NewCallbackHandler(&fakeSink{run: &runmodels.PipelineRun{ID: runID}}, nil)
	w := postFrame(t, h, runID.String(), "", `{"kind":"status","status":{"phase":"Running"}}`, nil)
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestCallback_UnknownRunNotFound(t *testing.T) {
	// Token covers the path id, but no run row exists for it → 404.
	id := uuid.New().String()
	h := NewCallbackHandler(&fakeSink{}, nil)
	w := postFrame(t, h, id, id, `{"kind":"log","log":{"chunk":"x"}}`, nil)
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestCallback_NonTerminalDoesNotCleanup(t *testing.T) {
	runID := uuid.New()
	sink := &fakeSink{run: &runmodels.PipelineRun{ID: runID, EnvironmentID: uuid.New(), CRName: "pr", CRNamespace: "ns"}}
	cleaned := 0
	h := NewCallbackHandler(sink, func(context.Context, uuid.UUID) error { cleaned++; return nil })
	w := postFrame(t, h, runID.String(), runID.String(), `{"kind":"status","status":{"phase":"Running"}}`, nil)
	require.Equal(t, http.StatusNoContent, w.Code)
	require.Equal(t, 0, cleaned)
	require.Len(t, sink.status, 1)
}

func TestCallback_LogFrameOverwritesEnvironment(t *testing.T) {
	runID := uuid.New()
	envID := uuid.New()
	sink := &fakeSink{run: &runmodels.PipelineRun{ID: runID, EnvironmentID: envID}}
	h := NewCallbackHandler(sink, nil)
	w := postFrame(t, h, runID.String(), runID.String(), `{"kind":"log","log":{"environmentId":"spoofed","pipelineRunName":"spoofed","chunk":"hello"}}`, nil)
	require.Equal(t, http.StatusNoContent, w.Code)
	require.Len(t, sink.logs, 1)
	require.Equal(t, envID.String(), sink.logs[0].EnvironmentID)
	require.Equal(t, "hello", sink.logs[0].Chunk)
}

func TestCallback_BadKindRejected(t *testing.T) {
	runID := uuid.New()
	sink := &fakeSink{run: &runmodels.PipelineRun{ID: runID, EnvironmentID: uuid.New()}}
	h := NewCallbackHandler(sink, nil)
	w := postFrame(t, h, runID.String(), runID.String(), `{"kind":"meh"}`, nil)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestCallback_DuplicateSegmentDoneAdvancesOnce(t *testing.T) {
	runID := uuid.New()
	dispatchID := uuid.New()
	sink := &fakeSink{run: &runmodels.PipelineRun{ID: runID, EnvironmentID: uuid.New()}}
	// Two hub replicas each handle a duplicate frame; the shared database CAS
	// lets only the first one retire the segment and advance the run.
	won := true
	hook := func(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
		current := won
		won = false
		return current, nil
	}
	for i := 0; i < 2; i++ {
		h := NewCallbackHandler(sink, nil)
		h.SetSegmentDoneHook(hook)
		body := `{"kind":"segment","segment":{"dispatchJobId":"` + dispatchID.String() + `","paused":false}}`
		w := postFrame(t, h, runID.String(), runID.String(), body, nil)
		require.Equal(t, http.StatusNoContent, w.Code)
	}
	require.Equal(t, 1, sink.advances, "duplicate segment frames must not enqueue two resume segments")
}
