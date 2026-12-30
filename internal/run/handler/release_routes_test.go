package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// GET /releases 与 /releases/snapshot/stream 都依赖 ResolveOrgScope 先把可见域注入 ctx；
// handler 读不到 scope 会 fail-closed 返回空集（admin 也看不到任何灰度行）。所以两者都
// 不能走 RegisterRoutes 的裸挂载，必须经 RegisterListRoute 带中间件注册——这两个测试
// 锁住该装配。
func TestReleaseHandler_RegisterRoutes_DoesNotMountBareList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h := &ReleaseHandler{}
	h.RegisterRoutes(r.Group("/api/v1"))

	for _, rt := range r.Routes() {
		if rt.Method == http.MethodGet && (rt.Path == "/api/v1/releases" || rt.Path == "/api/v1/releases/snapshot/stream") {
			t.Fatalf("RegisterRoutes must not mount %s bare; use RegisterListRoute so ResolveOrgScope runs first", rt.Path)
		}
	}
}

func TestReleaseHandler_RegisterListRoute_RunsOrgScopeBeforeHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var order []string
	// The handlers themselves need a service; stop the chain at the middleware so
	// this test only proves ordering, not the list query / SSE handshake.
	orgScope := func(c *gin.Context) {
		order = append(order, "orgScope")
		c.AbortWithStatus(http.StatusTeapot) // sentinel: middleware ran, handler must not
	}
	h := &ReleaseHandler{}
	h.RegisterListRoute(r.Group("/api/v1"), orgScope)

	for _, path := range []string{"/api/v1/releases", "/api/v1/releases/snapshot/stream?pipelineRunId=x"} {
		order = nil
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))

		if w.Code != http.StatusTeapot {
			t.Fatalf("%s: expected org-scope middleware to run first (sentinel 418), got %d", path, w.Code)
		}
		if len(order) != 1 || order[0] != "orgScope" {
			t.Fatalf("%s: expected exactly the org-scope middleware to run, got %v", path, order)
		}
	}
}
