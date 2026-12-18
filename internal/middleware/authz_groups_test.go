package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestAuthzGroups_IDsOnly：鉴权组视图 = 纯 KC 组 id（绑定以 id 为唯一匹配键，
// 路径只是显示名，不参与匹配）；display 侧 CurrentGroups 保持纯路径（userinfo
// 会把 groups 回显给 console）。
func TestAuthzGroups_IDsOnly(t *testing.T) {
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
	if len(got) != 2 || got[0] != "kc-group-1" || got[1] != "kc-group-2" {
		t.Fatalf("AuthzGroups must be exactly the group ids: %v", got)
	}
}

// TestAuthzGroups_NoIDsMeansNoGroupIdentity：无会话的认证路径（bearer JWT、
// PAT、run token）拿不到组 id，组授权对其不生效——与 PAT 的既有契约一致。
func TestAuthzGroups_NoIDsMeansNoGroupIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(contextKeyGroups, []string{"/admin"})
	if got := AuthzGroups(c); len(got) != 0 {
		t.Fatalf("a request without session-resolved ids must carry no group identity, got %v", got)
	}
	if got := CurrentGroupIDs(c); got != nil {
		t.Fatalf("JWT path must carry no group ids: %v", got)
	}
	// 路径仍可用于展示，但绝不能流入鉴权视图。
	if got := CurrentGroups(c); len(got) != 1 || got[0] != "/admin" {
		t.Fatalf("CurrentGroups must keep the display paths: %v", got)
	}
}
