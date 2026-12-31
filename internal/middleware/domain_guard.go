package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// Domain write guard (§10 / B1 映射表): one declarative table closes every
// console-facing write route that still registers on the bare api group.
// Rules come in two kinds, mirroring the two existing guard families:
//
//   - platform: RequirePlatformPermission semantics — HasPlatformPermission
//     on a global platform binding (org / target / catalog / credential /
//     environment onboarding, global release management).
//   - component: the §4 two-segment chain — resource ownership (a) then
//     component RBAC (b), with the route's resource id resolved to its
//     owning component exactly like the scoped group's wrap() does.
//
// Matching is by (method, FullPath) — the gin route template — so the table
// is checked in O(1) per request with zero route re-registration: handlers
// keep their single RegisterRoutes and main.go stays the only place that
// knows the mapping.
//
// Fail-open contract (deliberate): a mutating request whose route is NOT in
// the table passes through. The table is the SSOT of "which bare writes are
// closed"; the whitelist below records what stays open this round and why.
// Closing new routes = adding one table line in cmd/hub/guard_tables.go.
// 机械对账（#8 收口）：cmd/hub/main.go 启动期跑 middleware.AssertMutationCoverage
// ——每条 /api/v1 写路由必须命中「规则表 ∪ 白名单 ∪ guardedRoutes ∪ pre-auth 面」，
// 漏登即拒绝启动（fail-fast），本契约不再是注释型文档。

// DomainRule kinds.
const (
	DomainKindPlatform  = "platform"
	DomainKindComponent = "component"
	// DomainKindParent: the route's parent resource (named by Parent + a
	// Param or BodyField id) must be administered by the subject — org admin
	// of the parent's org, or a service-group / service admin grant on it
	// (shared/features/service-group.md §5.3). Falls back to the platform
	// permission so platform admins are never locked out; both false → 403.
	DomainKindParent = "parent"
)

// ParentAdminChecker answers the `parent` rule family's question.
// *permissionsvc.ServiceBindingService satisfies it.
type ParentAdminChecker interface {
	IsParentAdmin(parent string, id uuid.UUID, subject string, groups []string, orgAdminIDs []uuid.UUID) (bool, error)
}

// Parent resource kinds a `parent` rule may name.
const (
	ParentOrg          = "org"
	ParentServiceGroup = "service_group"
	ParentService      = "service"
)

// Extended resource kinds the domain guard resolves beyond pipeline/run.
const (
	ResourceStage       Resource = "stage"
	ResourceTask        Resource = "task"
	ResourceArtifact    Resource = "artifact"
	ResourceEnvironment Resource = "environment"
	ResourceVarBinding  Resource = "variable-group-binding"
)

// ComponentResolver resolves the extended resource kinds to their owning
// component. *permissionsvc.ExtendedLocator satisfies it.
type ComponentResolver interface {
	ComponentOfStage(id uuid.UUID) (uuid.UUID, error)
	ComponentOfTask(id uuid.UUID) (uuid.UUID, error)
	ComponentOfArtifact(id uuid.UUID) (uuid.UUID, error)
	ComponentOfEnvironment(id uuid.UUID) (uuid.UUID, error)
	ComponentOfVariableGroupBinding(id uuid.UUID) (uuid.UUID, error)
}

// DomainRule pins one write route to its required authorization.
type DomainRule struct {
	Method     string   // http.MethodPost / Put / Delete
	Path       string   // full gin route template, e.g. "/api/v1/orgs"
	Kind       string   // DomainKindPlatform | DomainKindComponent | DomainKindParent
	Permission string   // platform action or component action (parent kind: the fallback platform action)
	Resource   Resource // component kind: what the id identifies
	Param      string   // component / parent kind: path param carrying the id
	BodyField  string   // component / parent kind: JSON body field carrying the id (create routes)
	Parent     string   // parent kind: ParentOrg | ParentServiceGroup | ParentService
}

// RunnerFlowWhitelist documents the mutating routes deliberately left on the
// bare api group THIS ROUND: they are machine-flow endpoints (runner /
// provisioning / scanner), not console writes — gating them behind user RBAC
// would break the agent bootstrap and artifact transfer flows. Closing them
// needs a machine-identity decision (runner-auth design), tracked separately.
//
//	artifacts/upload-url        — archive task push；已自守收口（#28，
//	                              runner-auth.md §4）：key ∈ run 声明集 +
//	                              per-run token，仍留清单因豁免的是用户
//	                              RBAC 而非全部鉴权
//	artifacts/storage-url       — runner artifact consume；同上已自守收口
//	runs/:id/exec-callback      — in-hub executor 回灌（RUNNER-INHUB §8）：
//	                              per-run token 自守（RunTokenScopeGuard +
//	                              handler 内 runID 复核 + 身份字段覆写）
//	runs/:id/chart-values       — Build 任务容器回传版本包 values.yaml：
//	                              同上 per-run token 自守（RunTokenScopeGuard +
//	                              runID 复核 + component 从 run 反查）
//	runs/:id/artifacts/:name    — runner artifact upload
//	artifacts/:id/scan-result   — S-2 双通道回写，调用方未核实（console 或扫描器）
//	notifications/read-mark     — 用户自态游标（无需组件归属）
//	notifications/subscription  — 用户自态订阅
var RunnerFlowWhitelist = []string{
	"/api/v1/artifacts/upload-url",
	"/api/v1/artifacts/storage-url",
	"/api/v1/runs/:id/exec-callback",
	"/api/v1/runs/:id/chart-values",
	"/api/v1/runs/:id/artifacts/:name",
	"/api/v1/artifacts/:id/scan-result",
	"/api/v1/notifications/read-mark",
	"/api/v1/notifications/subscription",
}

func locateDomainComponent(loc ResourceLocator, xr ComponentResolver, res Resource, id uuid.UUID) (uuid.UUID, error) {
	switch res {
	case ResourcePipeline:
		if loc == nil {
			return uuid.Nil, errNoLocator
		}
		return loc.ComponentOfPipeline(id)
	case ResourceRun:
		if loc == nil {
			return uuid.Nil, errNoLocator
		}
		return loc.ComponentOfRun(id)
	case ResourceStage:
		return xr.ComponentOfStage(id)
	case ResourceTask:
		return xr.ComponentOfTask(id)
	case ResourceArtifact:
		return xr.ComponentOfArtifact(id)
	case ResourceEnvironment:
		return xr.ComponentOfEnvironment(id)
	case ResourceVarBinding:
		return xr.ComponentOfVariableGroupBinding(id)
	default:
		return id, nil
	}
}

// DomainWriteGuard enforces the rule table. Must run after Authenticator +
// UserContext (consumes subject / groups / orgs). Unmatched mutating routes
// pass through (fail-open, see above); reads always pass.
func DomainWriteGuard(
	pc PlatformPermissionChecker,
	cc PermissionChecker,
	loc ResourceLocator,
	xr ComponentResolver,
	own OwnershipChecker,
	orgs OrgAliasResolver,
	rules []DomainRule,
	parentAdmin ParentAdminChecker,
) gin.HandlerFunc {
	type ruleKey struct{ method, path string }
	table := make(map[ruleKey]DomainRule, len(rules))
	for _, r := range rules {
		table[ruleKey{r.Method, r.Path}] = r
	}
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}
		rule, ok := table[ruleKey{c.Request.Method, c.FullPath()}]
		if !ok {
			c.Next()
			return
		}
		subject, ok := CurrentSubject(c)
		if !ok {
			common.Fail(c, http.StatusUnauthorized, errNoSubject)
			c.Abort()
			return
		}

		if rule.Kind == DomainKindParent {
			// Resolve the parent id from the param or body, then ask whether
			// the subject administers it (org / group / service admin). The
			// subject's admin-org set is resolved once here from the same
			// CurrentOrgAdmins source every other org check uses.
			id, err := domainResourceID(c, rule)
			if err != nil {
				common.Fail(c, http.StatusBadRequest, err)
				c.Abort()
				return
			}
			orgAdminIDs, err := resolveOrgIDs(orgs, CurrentOrgAdmins(c))
			if err != nil {
				common.Fail(c, http.StatusInternalServerError, err)
				c.Abort()
				return
			}
			allowed, err := parentAdmin.IsParentAdmin(rule.Parent, id, subject, AuthzGroups(c), orgAdminIDs)
			if err != nil {
				common.Fail(c, http.StatusInternalServerError, err)
				c.Abort()
				return
			}
			if !allowed {
				// Fallback: platform permission (same action as the platform
				// rule family) so platform admins always pass.
				pallowed, err := pc.HasPlatformPermission(nil, subject, AuthzGroups(c), rule.Permission)
				if err != nil {
					common.Fail(c, http.StatusInternalServerError, err)
					c.Abort()
					return
				}
				if !pallowed {
					common.Fail(c, http.StatusForbidden, errForbidden)
					c.Abort()
					return
				}
			}
			c.Next()
			return
		}

		if rule.Kind == DomainKindPlatform {
			allowed, err := pc.HasPlatformPermission(nil, subject, AuthzGroups(c), rule.Permission)
			if err != nil {
				common.Fail(c, http.StatusInternalServerError, err)
				c.Abort()
				return
			}
			if !allowed {
				common.Fail(c, http.StatusForbidden, errForbidden)
				c.Abort()
				return
			}
			c.Next()
			return
		}

		// Component kind: resolve the route's resource id to its owning
		// component, then the §4 two-segment chain (ownership, RBAC).
		id, err := domainResourceID(c, rule)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, err)
			c.Abort()
			return
		}
		componentID, err := locateDomainComponent(loc, xr, rule.Resource, id)
		if err != nil {
			common.Fail(c, locateStatus(err), err)
			c.Abort()
			return
		}

		orgIDs, err := resolveOrgIDs(orgs, CurrentOrgs(c))
		if err != nil {
			common.Fail(c, http.StatusInternalServerError, err)
			c.Abort()
			return
		}
		allowed, oerr := own.AllowsComponent(componentID, orgIDs)
		if oerr != nil {
			common.Fail(c, http.StatusInternalServerError, oerr)
			c.Abort()
			return
		}
		if !allowed {
			common.Fail(c, http.StatusForbidden, errOutOfOrg)
			c.Abort()
			return
		}
		permitted, rerr := cc.HasPermission(componentID, subject, AuthzGroups(c), rule.Permission)
		if rerr != nil {
			common.Fail(c, http.StatusInternalServerError, rerr)
			c.Abort()
			return
		}
		if !permitted {
			common.Fail(c, http.StatusForbidden, errForbidden)
			c.Abort()
			return
		}
		c.Next()
	}
}

// domainResourceID extracts the resource id from the path param or, for
// create routes, from a JSON body field (body re-wrapped so the handler can
// still bind it).
func domainResourceID(c *gin.Context, rule DomainRule) (uuid.UUID, error) {
	if rule.Param != "" {
		return resourceID(c, rule.Param)
	}
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return uuid.Nil, err
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return uuid.Nil, err
	}
	v, ok := body[rule.BodyField]
	if !ok {
		return uuid.Nil, errNoParam
	}
	s, ok := v.(string)
	if !ok {
		return uuid.Nil, errNoParam
	}
	return uuid.Parse(s)
}
