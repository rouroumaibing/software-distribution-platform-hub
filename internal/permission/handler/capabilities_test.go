package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// setTestSubject injects the RBAC subject the way middleware.UserContext does,
// so handler-level tests can exercise the subject contract without Keycloak.
func setTestSubject(subject string, groups []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set("auth.subject", subject)
		c.Set("auth.groups", groups)
		c.Next()
	}
}

// The capabilities endpoint is a subject-contract endpoint: the two failure
// shapes (no subject -> 401, malformed id -> 400) are the part this handler
// owns; the action resolution itself is BindingService's, covered there.
func TestCapabilitiesSubjectAndIdContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewCapabilitiesHandler(nil) // service is never reached in these paths

	t.Run("no subject -> 401", func(t *testing.T) {
		r := gin.New()
		r.GET("/components/:id/capabilities", h.Get)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/components/00000000-0000-0000-0000-000000000001/capabilities", nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("want 401, got %d", w.Code)
		}
	})

	t.Run("bad component id -> 400", func(t *testing.T) {
		r := gin.New()
		r.GET("/components/:id/capabilities", setTestSubject("sub-x", nil), h.Get)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/components/not-a-uuid/capabilities", nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("want 400, got %d", w.Code)
		}
	})
}
