package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// scope=read 的 PAT 命中写方法 → 403；GET 放行；无 PATScope 的身份（JWT/会话）不受影响。
func TestRequirePATWriteScope(t *testing.T) {
	build := func(patScope string) *gin.Engine {
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(contextKeyClaims, keycloakClaims{Subject: "sub-1", PATScope: patScope})
			c.Next()
		})
		r.Use(RequirePATWriteScope())
		r.POST("/api/v1/things", func(c *gin.Context) { c.Status(http.StatusTeapot) })
		r.GET("/api/v1/things", func(c *gin.Context) { c.Status(http.StatusTeapot) })
		return r
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/things", nil)
	build("read").ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("read-scope POST: got %d, want 403", w.Code)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/things", nil)
	build("read").ServeHTTP(w, req)
	if w.Code != http.StatusTeapot {
		t.Fatalf("read-scope GET: got %d, want handler (418)", w.Code)
	}

	for _, scope := range []string{"write", ""} {
		w = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/api/v1/things", nil)
		build(scope).ServeHTTP(w, req)
		if w.Code != http.StatusTeapot {
			t.Fatalf("scope=%q POST: got %d, want handler (418)", scope, w.Code)
		}
	}
}
