package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// `parent` 规则族（shared/features/service-group.md §5.3）：父资源管理员放行；
// 非管理员回退平台权限；两者皆无 → 403。三条路径各一测，加一条 body 取 id 的
// 用例（POST /services 的 serviceGroupId 来自 body）。

type fakeParentAdmin struct {
	allowed bool
	gotKind string
	gotID   uuid.UUID
}

func (f *fakeParentAdmin) IsParentAdmin(parent string, id uuid.UUID, subject string, groups []string, orgAdminIDs []uuid.UUID) (bool, error) {
	f.gotKind, f.gotID = parent, id
	return f.allowed, nil
}

func parentRouter(rules []DomainRule, plat *fakePlatformChecker, pa *fakeParentAdmin) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(contextKeySubject, "sub-1")
		c.Set(contextKeyGroups, []string{})
		c.Set(contextKeyOrgs, []string{})
		c.Set(contextKeyOrgAdmins, []string(nil))
		c.Next()
	})
	r.Use(DomainWriteGuard(plat, nil, fakePipelineLocator{}, nil, nil, fakeOrgIDs{}, rules, pa))
	r.POST("/api/v1/services", func(c *gin.Context) { c.Status(http.StatusTeapot) })
	r.PUT("/api/v1/service-groups/:id", func(c *gin.Context) { c.Status(http.StatusTeapot) })
	return r
}

func TestParentRule_AdminPasses(t *testing.T) {
	gid := uuid.New()
	r := parentRouter([]DomainRule{{Method: http.MethodPost, Path: "/api/v1/services", Kind: DomainKindParent,
		Permission: "iam:user:manage", Parent: ParentServiceGroup, BodyField: "serviceGroupId"}},
		&fakePlatformChecker{allowed: false}, &fakeParentAdmin{allowed: true})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/services", strings.NewReader(`{"serviceGroupId":"`+gid.String()+`"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTeapot {
		t.Fatalf("parent admin must pass, got %d", w.Code)
	}
}

func TestParentRule_FallsBackToPlatform(t *testing.T) {
	gid := uuid.New()
	pa := &fakeParentAdmin{allowed: false}
	r := parentRouter([]DomainRule{{Method: http.MethodPost, Path: "/api/v1/services", Kind: DomainKindParent,
		Permission: "iam:user:manage", Parent: ParentServiceGroup, BodyField: "serviceGroupId"}},
		&fakePlatformChecker{allowed: true}, pa)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/services", strings.NewReader(`{"serviceGroupId":"`+gid.String()+`"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTeapot {
		t.Fatalf("platform admin must pass via fallback, got %d", w.Code)
	}
	if pa.gotID != gid {
		t.Fatalf("parent id must be read from the body field, got %s", pa.gotID)
	}
}

func TestParentRule_BothFalseIs403(t *testing.T) {
	gid := uuid.New()
	r := parentRouter([]DomainRule{{Method: http.MethodPut, Path: "/api/v1/service-groups/:id", Kind: DomainKindParent,
		Permission: "iam:user:manage", Parent: ParentServiceGroup, Param: "id"}},
		&fakePlatformChecker{allowed: false}, &fakeParentAdmin{allowed: false})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/v1/service-groups/"+gid.String(), nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("no parent admin and no platform permission must be 403, got %d", w.Code)
	}
}
