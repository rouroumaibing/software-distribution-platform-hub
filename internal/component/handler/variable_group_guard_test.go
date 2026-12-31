package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// 变量组 PUT/DELETE 的守卫在 handler 内（RequireParentAdmin）。关键断言：
// CanManage 收到的是**变量组所属的服务群 id**，不是变量组 id——规则表的
// param 形态表达不了这层反查，这正是守卫下沉到 handler 的原因。

type fakeParentChecker struct {
	allowed bool
	gotType string
	gotID   uuid.UUID
}

func (f *fakeParentChecker) CanManage(resourceType string, resourceID uuid.UUID, _ string, _ []string, _ []uuid.UUID) (bool, error) {
	f.gotType, f.gotID = resourceType, resourceID
	return f.allowed, nil
}

type fakePlatChecker struct {
	allowed bool
	calls   int
}

func (f *fakePlatChecker) HasPlatformPermission(_ *uuid.UUID, _ string, _ []string, _ string) (bool, error) {
	f.calls++
	return f.allowed, nil
}

func vgRouter(pa *fakeParentChecker, pc *fakePlatChecker, groupID uuid.UUID) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("auth.subject", "sub-1"); c.Next() })
	h := &VariableGroupHandler{
		svc:       nil,
		admin:     pa,
		pc:        pc,
		orgAdmins: func(*gin.Context) ([]uuid.UUID, error) { return nil, nil },
		groupOf:   func(uuid.UUID) (uuid.UUID, error) { return groupID, nil },
	}
	guarded := func(c *gin.Context) {
		if !h.requireParentOf(c, c.Param("id")) {
			return
		}
		c.Status(http.StatusTeapot)
	}
	r.PUT("/variable-groups/:id", guarded)
	r.DELETE("/variable-groups/:id", guarded)
	return r
}

// 服务群管理员 → 放行，且 CanManage 拿到的是服务群 id。
func TestVariableGroupGuard_AdminPassesWithServiceGroupID(t *testing.T) {
	gid := uuid.New()
	pa := &fakeParentChecker{allowed: true}
	pc := &fakePlatChecker{}
	r := vgRouter(pa, pc, gid)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/variable-groups/"+uuid.NewString(), strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTeapot {
		t.Fatalf("parent admin must pass, got %d", w.Code)
	}
	if pa.gotType != "service_group" || pa.gotID != gid {
		t.Fatalf("CanManage called with (%s, %s), want (service_group, %s)", pa.gotType, pa.gotID, gid)
	}
	if pc.calls != 0 {
		t.Fatalf("platform fallback consulted despite parent admin")
	}
}

// 非管理员、但有平台权限 → 放行（回退路径）。
func TestVariableGroupGuard_FallsBackToPlatform(t *testing.T) {
	pa := &fakeParentChecker{allowed: false}
	pc := &fakePlatChecker{allowed: true}
	r := vgRouter(pa, pc, uuid.New())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/variable-groups/"+uuid.NewString(), nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTeapot {
		t.Fatalf("platform permission must pass, got %d", w.Code)
	}
}

// 两者皆无 → 403。
func TestVariableGroupGuard_RejectsWithoutAnyGrant(t *testing.T) {
	pa := &fakeParentChecker{allowed: false}
	pc := &fakePlatChecker{allowed: false}
	r := vgRouter(pa, pc, uuid.New())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/variable-groups/"+uuid.NewString(), nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d", w.Code)
	}
}
