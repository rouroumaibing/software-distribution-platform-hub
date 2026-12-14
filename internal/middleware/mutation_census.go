package middleware

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
)

// #8 收口：fail-open 契约的机械对账。DomainWriteGuard 的规则表是「裸 api 写
// 已关」的 SSOT、RunnerFlowWhitelist 是留观清单——过去两者都只是注释型文档，
// 新增写路由忘登记就默认裸奔。本文件把对账变成启动期 fail-fast：
//
//	所有 /api/v1 下的非安全方法路由，必须命中以下四类之一：
//	  a. DomainWriteGuard 规则表（console 写，已收口）；
//	  b. RunnerFlowWhitelist（机器流留观）；
//	  c. main.go guardedRoutes 登记的守卫组路由（scoped /
//	     platformGroup / auditGroup / agentOpApprovalGroup——各组自带
//	     权限中间件，模板经反向断言校验存在）；
//	  d. 显式 extra 前缀 / 路由（pre-auth 面：登录 / 签名 URL / webhook /
//	     告警 ingestion——各有独立门，见 main.go 传参处的注释）。
//	任何新写路由未登记 → hub 拒绝启动。反向断言（登记的路由必须真实存在）
//	同时拦住 wrap/守卫组注册路径的拼写漂移。
//
// 推翻条件（gap-analysis D4）：若未来出现频繁新增机器流端点的场景，启动失败
// 误伤装配时改回 CI 软告警——届时删本文件调用点，登记表语义保持不变。

// RouteKey is one (method, route-template) pair.
type RouteKey struct {
	Method string
	Path   string
}

// GuardedRoute 判据与登记位置：scoped / platformGroup / auditGroup /
// agentOpApprovalGroup 四个守卫组的全部**非安全方法**路由模板，登记在
// cmd/hub/main.go 的 guardedRoutes（与 gin 路由注册逐行对照维护；census 的
// 反向断言保证每个条目真实存在，漏登/错拼都会启动失败——它不是注释型文档）。

// AssertMutationCoverage verifies the mutation-coverage contract over the
// engine's registered routes. Scope: paths under /api/v1 (the surface the
// domain guard's contract talks about). Returns a non-nil error listing every
// uncovered or dangling key; main.go fails fast on it.
func AssertMutationCoverage(router *gin.Engine, rules []DomainRule, whitelist []string, guarded []RouteKey, extraPrefixes, extraRoutes []string) error {
	rulesSet := make(map[RouteKey]struct{}, len(rules))
	for _, r := range rules {
		rulesSet[RouteKey{r.Method, r.Path}] = struct{}{}
	}
	whitelistSet := make(map[string]struct{}, len(whitelist))
	for _, p := range whitelist {
		whitelistSet[p] = struct{}{}
	}
	guardedSet := make(map[RouteKey]struct{}, len(guarded))
	for _, k := range guarded {
		guardedSet[k] = struct{}{}
	}
	extraSet := make(map[string]struct{}, len(extraRoutes))
	for _, p := range extraRoutes {
		extraSet[p] = struct{}{}
	}

	type covered struct{ by string }
	engine := make(map[RouteKey]string)
	var uncovered []string
	for _, ri := range router.Routes() {
		key := RouteKey{ri.Method, ri.Path}
		if !strings.HasPrefix(ri.Path, "/api/v1/") {
			continue
		}
		switch ri.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			continue
		}
		engine[key] = ri.Handler
		switch {
		case matchRuleKey(rulesSet, key):
		case inSet(whitelistSet, ri.Path):
			// 白名单按路径模板放行该路径上的全部机器流方法。
		case inKeySet(guardedSet, key):
		case prefixMatch(extraPrefixes, ri.Path):
		case inSet(extraSet, ri.Path):
		default:
			uncovered = append(uncovered, fmt.Sprintf("%s %s (%s)", ri.Method, ri.Path, ri.Handler))
		}
	}
	// 反向断言：守卫组登记的每个非安全方法路由必须真实存在于引擎
	// ——登记路径打错字时启动即报，而不是留下一条永不命中的规则。
	var dangling []string
	for k := range guardedSet {
		if k.Method == http.MethodGet || k.Method == http.MethodHead || k.Method == http.MethodOptions {
			continue
		}
		if _, ok := engine[k]; !ok {
			dangling = append(dangling, fmt.Sprintf("%s %s", k.Method, k.Path))
		}
	}
	if len(uncovered) == 0 && len(dangling) == 0 {
		applog.Infof("hub: mutation-coverage census passed (%d /api/v1 mutating routes, %d rules, %d whitelist, %d guarded)", len(engine), len(rules), len(whitelist), len(guarded))
		return nil
	}
	msg := ""
	for _, u := range uncovered {
		msg += "\n  uncovered: " + u
	}
	for _, d := range dangling {
		msg += "\n  dangling:  " + d
	}
	return fmt.Errorf("mutation-coverage census failed (add the route to domainRules / RunnerFlowWhitelist / a guarded group, or the documented extra list):%s", msg)
}

func matchRuleKey(rulesSet map[RouteKey]struct{}, key RouteKey) bool {
	_, ok := rulesSet[key]
	return ok
}

func inSet(set map[string]struct{}, path string) bool {
	_, ok := set[path]
	return ok
}

func inKeySet(set map[RouteKey]struct{}, key RouteKey) bool {
	_, ok := set[key]
	return ok
}

func prefixMatch(prefixes []string, path string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}
