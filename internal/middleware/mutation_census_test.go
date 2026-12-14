package middleware

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestAssertMutationCoverage_PassesOnCoveredRoute(t *testing.T) {
	r := gin.New()
	r.POST("/api/v1/artifacts/:id", func(c *gin.Context) {})
	err := AssertMutationCoverage(r,
		[]DomainRule{{Method: http.MethodPost, Path: "/api/v1/artifacts/:id"}},
		nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("规则表命中的路由应通过: %v", err)
	}
}

func TestAssertMutationCoverage_FailsOnUncoveredRoute(t *testing.T) {
	r := gin.New()
	r.POST("/api/v1/rogue", func(c *gin.Context) {})
	err := AssertMutationCoverage(r, nil, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "/api/v1/rogue") {
		t.Fatalf("未覆盖写路由必须失败并点名路由, got %v", err)
	}
}

func TestAssertMutationCoverage_WhitelistAndGuardedAndExtra(t *testing.T) {
	r := gin.New()
	r.POST("/api/v1/runs/:id/artifacts/:name", func(c *gin.Context) {})              // 机器流白名单
	r.DELETE("/api/v1/me/tokens/:id", func(c *gin.Context) {})                       // 守卫组登记
	r.POST("/api/v1/auth/login", func(c *gin.Context) {})                            // pre-auth 前缀
	r.POST("/api/v1/webhooks/pipeline-triggers/:triggerId", func(c *gin.Context) {}) // extra 路由
	err := AssertMutationCoverage(r,
		nil,
		[]string{"/api/v1/runs/:id/artifacts/:name"},
		[]RouteKey{{Method: http.MethodDelete, Path: "/api/v1/me/tokens/:id"}},
		[]string{"/api/v1/auth/"},
		[]string{"/api/v1/webhooks/pipeline-triggers/:triggerId"})
	if err != nil {
		t.Fatalf("四类覆盖面都应通过: %v", err)
	}
}

func TestAssertMutationCoverage_DanglingGuardedEntry(t *testing.T) {
	r := gin.New()
	r.DELETE("/api/v1/me/tokens/:id", func(c *gin.Context) {})
	// 登记表写了 /me/tokens/x（typo）——反向断言必须抓住。
	err := AssertMutationCoverage(r, nil, nil,
		[]RouteKey{{Method: http.MethodDelete, Path: "/api/v1/me/tokens/x"}},
		nil, nil)
	if err == nil || !strings.Contains(err.Error(), "dangling") {
		t.Fatalf("登记表错拼必须被反向断言抓住, got %v", err)
	}
}

func TestAssertMutationCoverage_SafeMethodsAndNonApiV1Ignored(t *testing.T) {
	r := gin.New()
	r.GET("/api/v1/runs", func(c *gin.Context) {})                   // 读不查
	r.POST("/internal/coordination/report", func(c *gin.Context) {}) // 非 /api/v1 不查
	if err := AssertMutationCoverage(r, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("读路由与非 /api/v1 路由不参与对账: %v", err)
	}
}
