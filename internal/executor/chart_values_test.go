package executor

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

type fakeRunComponentResolver struct {
	runID       uuid.UUID
	componentID uuid.UUID
	err         error
}

func (f *fakeRunComponentResolver) ComponentOfRun(runID uuid.UUID) (uuid.UUID, error) {
	if f.err != nil {
		return uuid.Nil, f.err
	}
	if runID != f.runID {
		return uuid.Nil, common.ErrResourceNotFound
	}
	return f.componentID, nil
}

type fakeChartSink struct {
	componentID uuid.UUID
	values      json.RawMessage
	source      string
	chartName   string
	chartVer    string
	runID       *uuid.UUID
	err         error
}

func (f *fakeChartSink) UpsertChartValues(componentID uuid.UUID, values json.RawMessage, source, chartName, chartVersion string, runID *uuid.UUID) error {
	if f.err != nil {
		return f.err
	}
	f.componentID, f.values, f.source, f.chartName, f.chartVer, f.runID = componentID, values, source, chartName, chartVersion, runID
	return nil
}

func putChartValues(t *testing.T, h *ChartValuesHandler, pathRunID, tokenRunID, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/api/v1/runs/:id/chart-values", func(c *gin.Context) {
		if tokenRunID != "" {
			middleware.InjectRunToken(c, middleware.RunTokenIdentity{RunID: tokenRunID})
		}
		h.Handle(c)
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/runs/"+pathRunID+"/chart-values", strBody(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// 两个关键不变量：① 没有 run token → 401（scope guard 在生产里挡，handler
// 自身也要挡，防直接挂载）；② token 的 run ≠ 路径 run → 401（容器只能写
// 自己 run 所属组件的默认值）。
func TestChartValues_RequiresMatchingRunToken(t *testing.T) {
	h := NewChartValuesHandler(&fakeRunComponentResolver{}, &fakeChartSink{})
	runID := uuid.New()
	body := `{"values":{"replicas":1}}`

	require.Equal(t, http.StatusUnauthorized, putChartValues(t, h, runID.String(), "", body).Code)
	require.Equal(t, http.StatusUnauthorized, putChartValues(t, h, runID.String(), uuid.NewString(), body).Code)
}

func TestChartValues_WritesComponentResolvedFromRun(t *testing.T) {
	runID, compID := uuid.New(), uuid.New()
	sink := &fakeChartSink{}
	h := NewChartValuesHandler(&fakeRunComponentResolver{runID: runID, componentID: compID}, sink)

	w := putChartValues(t, h, runID.String(), runID.String(),
		`{"values":{"image":{"tag":"1.0"}},"source":"pkg-1.0.tgz","chartName":"demo","chartVersion":"1.0"}`)
	require.Equal(t, http.StatusNoContent, w.Code)

	require.Equal(t, compID, sink.componentID, "component must come from the run, never from the body")
	require.JSONEq(t, `{"image":{"tag":"1.0"}}`, string(sink.values))
	require.Equal(t, "pkg-1.0.tgz", sink.source)
	require.Equal(t, "demo", sink.chartName)
	require.Equal(t, "1.0", sink.chartVer)
	require.NotNil(t, sink.runID)
	require.Equal(t, runID, *sink.runID)
}

func TestChartValues_BadInputs(t *testing.T) {
	h := NewChartValuesHandler(&fakeRunComponentResolver{}, &fakeChartSink{})
	runID := uuid.NewString()

	cases := map[string]struct{ path, body string }{
		"bad run id":   {"not-a-uuid", `{"values":{}}`},
		"bad body":     {runID, `{not json`},
		"empty values": {runID, `{"source":"x"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := putChartValues(t, h, tc.path, tc.path, tc.body)
			require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", tc.body)
		})
	}
}

func TestChartValues_UnknownRunIs404(t *testing.T) {
	runID := uuid.NewString()
	h := NewChartValuesHandler(&fakeRunComponentResolver{err: common.ErrResourceNotFound}, &fakeChartSink{})
	w := putChartValues(t, h, runID, runID, `{"values":{}}`)
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestChartValues_SinkErrorPassesThrough(t *testing.T) {
	runID := uuid.New()
	// sink 抛 400（非对象 values）→ handler 不得塌成 500。
	h := NewChartValuesHandler(
		&fakeRunComponentResolver{runID: runID, componentID: uuid.New()},
		&fakeChartSink{err: common.ErrBadRequest.WithError(errors.New("values is not an object"))},
	)
	w := putChartValues(t, h, runID.String(), runID.String(), `{"values":[1]}`)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

// YAML body（Build postflight 发的形态）：hub 侧解码为 JSON 后交给 sink，
// 元数据从 query 取。这样任务容器不需要任何 YAML 工具链。
func TestChartValues_YAMLBodyDecodedToJSON(t *testing.T) {
	runID, compID := uuid.New(), uuid.New()
	sink := &fakeChartSink{}
	h := NewChartValuesHandler(&fakeRunComponentResolver{runID: runID, componentID: compID}, sink)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/api/v1/runs/:id/chart-values", func(c *gin.Context) {
		middleware.InjectRunToken(c, middleware.RunTokenIdentity{RunID: runID.String()})
		h.Handle(c)
	})
	body := "replicaCount: 2\nimage:\n  repository: nginx\n  tag: \"1.25\"\n"
	req := httptest.NewRequest(http.MethodPut,
		"/api/v1/runs/"+runID.String()+"/chart-values?source=nginx-v1.tgz&chartName=nginx&chartVersion=1.0.0",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/yaml")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	require.JSONEq(t, `{"replicaCount":2,"image":{"repository":"nginx","tag":"1.25"}}`, string(sink.values),
		"YAML must be stored as JSON; quoted tag must stay a string")
	require.Equal(t, "nginx-v1.tgz", sink.source)
	require.Equal(t, "nginx", sink.chartName)
	require.Equal(t, "1.0.0", sink.chartVer)
}

func TestChartValues_InvalidYAMLIs400(t *testing.T) {
	runID := uuid.New()
	h := NewChartValuesHandler(
		&fakeRunComponentResolver{runID: runID, componentID: uuid.New()}, &fakeChartSink{})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/api/v1/runs/:id/chart-values", func(c *gin.Context) {
		middleware.InjectRunToken(c, middleware.RunTokenIdentity{RunID: runID.String()})
		h.Handle(c)
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/runs/"+runID.String()+"/chart-values", strings.NewReader("a: [unclosed"))
	req.Header.Set("Content-Type", "application/yaml")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
}
