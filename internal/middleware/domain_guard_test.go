package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// --- fakes ---------------------------------------------------------------

type fakePlatformChecker struct{ allowed bool }

func (f *fakePlatformChecker) HasPlatformPermission(orgID *uuid.UUID, subject string, groups []string, permission string) (bool, error) {
	return f.allowed, nil
}

type fakePermChecker struct{ allowed bool }

func (f *fakePermChecker) HasPermission(componentID uuid.UUID, subject string, groups []string, permission string) (bool, error) {
	return f.allowed, nil
}

type fakeOwnership struct{ allowed bool }

func (f *fakeOwnership) AllowsComponent(componentID uuid.UUID, orgIDs []uuid.UUID) (bool, error) {
	return f.allowed, nil
}

type fakeOrgIDs struct{}

func (fakeOrgIDs) IDsBySlugs(slugs []string) (map[string]uuid.UUID, error) {
	return map[string]uuid.UUID{}, nil
}

type fakePipelineLocator struct{}

func (fakePipelineLocator) ComponentOfPipeline(id uuid.UUID) (uuid.UUID, error) { return id, nil }
func (fakePipelineLocator) ComponentOfRun(id uuid.UUID) (uuid.UUID, error)      { return id, nil }

// --- helpers -------------------------------------------------------------

func guardRouter(rules []DomainRule, plat *fakePlatformChecker, perm *fakePermChecker, own *fakeOwnership) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(contextKeySubject, "sub-1")
		c.Set(contextKeyGroups, []string{})
		c.Set(contextKeyOrgs, []string{})
		c.Next()
	})
	r.Use(DomainWriteGuard(plat, perm, fakePipelineLocator{}, nil, own, fakeOrgIDs{}, rules, nil))
	r.POST("/api/v1/orgs", func(c *gin.Context) { c.Status(http.StatusTeapot) })
	r.POST("/api/v1/pipelines", func(c *gin.Context) { c.Status(http.StatusTeapot) })
	r.PUT("/api/v1/stages/:id", func(c *gin.Context) { c.Status(http.StatusTeapot) })
	r.POST("/api/v1/unlisted", func(c *gin.Context) { c.Status(http.StatusTeapot) })
	return r
}

func doReq(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// --- tests ---------------------------------------------------------------

// 平台域规则：无平台权限 → 403；有权限 → 放行到 handler。
func TestDomainGuard_PlatformRule(t *testing.T) {
	rules := []DomainRule{{Method: http.MethodPost, Path: "/api/v1/orgs", Kind: DomainKindPlatform, Permission: "org:org:manage"}}

	r := guardRouter(rules, &fakePlatformChecker{allowed: false}, nil, nil)
	if w := doReq(r, http.MethodPost, "/api/v1/orgs", "{}"); w.Code != http.StatusForbidden {
		t.Fatalf("no platform permission: got %d, want 403", w.Code)
	}

	r = guardRouter(rules, &fakePlatformChecker{allowed: true}, nil, nil)
	if w := doReq(r, http.MethodPost, "/api/v1/orgs", "{}"); w.Code != http.StatusTeapot {
		t.Fatalf("with permission: got %d, want handler (418)", w.Code)
	}
}

// 组件域规则：ownership 不过 → 403（资源归属）；RBAC 不过 → 403；双过 → 放行。
func TestDomainGuard_ComponentRule_TwoSegments(t *testing.T) {
	rules := []DomainRule{{Method: http.MethodPost, Path: "/api/v1/pipelines", Kind: DomainKindComponent, Permission: "pipeline:pipeline:create", Resource: ResourceComponent, BodyField: "componentId"}}
	body := `{"componentId":"` + uuid.New().String() + `","name":"p"}`

	r := guardRouter(rules, nil, &fakePermChecker{allowed: true}, &fakeOwnership{allowed: false})
	if w := doReq(r, http.MethodPost, "/api/v1/pipelines", body); w.Code != http.StatusForbidden {
		t.Fatalf("ownership failed: got %d, want 403", w.Code)
	}

	r = guardRouter(rules, nil, &fakePermChecker{allowed: false}, &fakeOwnership{allowed: true})
	if w := doReq(r, http.MethodPost, "/api/v1/pipelines", body); w.Code != http.StatusForbidden {
		t.Fatalf("rbac failed: got %d, want 403", w.Code)
	}

	r = guardRouter(rules, nil, &fakePermChecker{allowed: true}, &fakeOwnership{allowed: true})
	if w := doReq(r, http.MethodPost, "/api/v1/pipelines", body); w.Code != http.StatusTeapot {
		t.Fatalf("both pass: got %d, want handler (418)", w.Code)
	}
}

// 未列入规则表的写路由放行（fail-open，表是真源）。
func TestDomainGuard_UnlistedWritePasses(t *testing.T) {
	r := guardRouter(nil, &fakePlatformChecker{allowed: false}, &fakePermChecker{allowed: false}, &fakeOwnership{allowed: false})
	if w := doReq(r, http.MethodPost, "/api/v1/unlisted", "{}"); w.Code != http.StatusTeapot {
		t.Fatalf("unlisted write: got %d, want handler (418)", w.Code)
	}
}

// GET 一律放行——读侧本轮不动（D4）。
func TestDomainGuard_ReadAlwaysPasses(t *testing.T) {
	rules := []DomainRule{{Method: http.MethodPost, Path: "/api/v1/orgs", Kind: DomainKindPlatform, Permission: "org:org:manage"}}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(contextKeySubject, "sub-1"); c.Next() })
	r.Use(DomainWriteGuard(&fakePlatformChecker{allowed: false}, nil, fakePipelineLocator{}, nil, nil, fakeOrgIDs{}, rules, nil))
	r.GET("/api/v1/orgs", func(c *gin.Context) { c.Status(http.StatusTeapot) })
	if w := doReq(r, http.MethodGet, "/api/v1/orgs", ""); w.Code != http.StatusTeapot {
		t.Fatalf("GET bypass: got %d, want handler (418)", w.Code)
	}
}
