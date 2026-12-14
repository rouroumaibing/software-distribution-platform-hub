package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestAuthzGroups_UnionOfPathsAndIDs：鉴权组视图 = 路径 ∪ 组 id；display 侧
// CurrentGroups 必须保持纯路径（userinfo 会把 groups 回显给 console）。
func TestAuthzGroups_UnionOfPathsAndIDs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(contextKeyGroups, []string{"/admin", "/org:team-a"})
	c.Set(contextKeyGroupIDs, []string{"kc-group-1", "kc-group-2"})

	if got := CurrentGroups(c); len(got) != 2 {
		t.Fatalf("CurrentGroups must stay paths-only: %v", got)
	}
	if got := CurrentGroupIDs(c); len(got) != 2 || got[0] != "kc-group-1" {
		t.Fatalf("CurrentGroupIDs mismatch: %v", got)
	}
	got := AuthzGroups(c)
	if len(got) != 4 {
		t.Fatalf("AuthzGroups must be the union: %v", got)
	}
	for _, want := range []string{"/admin", "/org:team-a", "kc-group-1", "kc-group-2"} {
		found := false
		for _, g := range got {
			if g == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("AuthzGroups missing %q: %v", want, got)
		}
	}
}

func TestAuthzGroups_NoIDsMeansPathsOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(contextKeyGroups, []string{"/admin"})
	// JWT 路径：无 group ids（token claim 只有路径）。
	if got := AuthzGroups(c); len(got) != 1 || got[0] != "/admin" {
		t.Fatalf("JWT path must fall back to pure paths: %v", got)
	}
	if got := CurrentGroupIDs(c); got != nil {
		t.Fatalf("JWT path must carry no group ids: %v", got)
	}
}
