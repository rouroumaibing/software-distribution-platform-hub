package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// Org scope resolution for global collection endpoints (#2 收口)：/runs 这类
// 无资源 id 的全局列表需要一个「主体可见域」而不是单资源鉴权——中间件把主体的
// 组织成员身份解析成本地 org id 集合放进 ctx，service 层落 org_id IN 过滤。
//
// 平台管理员旁路：持有平台级动作（/admin L1 同款 iam:user:manage，种子 admin
// 已含）的主体跳过过滤全量可查——全局巡视视角与 RequireAuditAccess 的双通道
// 先例一致；其余主体只看所属组织，无组织成员身份 = 空集（列表语义，非 403）。

const (
	contextKeyOrgScopeAll = "sdp:orgScopeAll"
	contextKeyOrgScopeIDs = "sdp:orgScopeIDs"
)

// ResolveOrgScope computes the caller's visible org set and pins it on the
// request context. perm is the platform action that grants the unfiltered
// view (all-runs巡视 for platform admins). Runs after Authenticator +
// UserContext: consumes subject / groups / org aliases.
func ResolveOrgScope(pc PlatformPermissionChecker, perm string, orgs OrgAliasResolver) gin.HandlerFunc {
	return func(c *gin.Context) {
		subject, ok := CurrentSubject(c)
		if !ok {
			common.Fail(c, http.StatusUnauthorized, errNoSubject)
			c.Abort()
			return
		}
		if pc != nil {
			allowed, err := pc.HasPlatformPermission(nil, subject, AuthzGroups(c), perm)
			if err != nil {
				common.Fail(c, http.StatusInternalServerError, err)
				c.Abort()
				return
			}
			if allowed {
				c.Set(contextKeyOrgScopeAll, true)
				c.Next()
				return
			}
		}
		orgIDs, err := resolveOrgIDs(orgs, CurrentOrgs(c))
		if err != nil {
			common.Fail(c, http.StatusInternalServerError, err)
			c.Abort()
			return
		}
		c.Set(contextKeyOrgScopeIDs, orgIDs)
		c.Next()
	}
}

// OrgScopeAll reports whether the caller was granted the unfiltered view.
func OrgScopeAll(c *gin.Context) bool {
	raw, exists := c.Get(contextKeyOrgScopeAll)
	if !exists {
		return false
	}
	all, ok := raw.(bool)
	return ok && all
}

// OrgScopeIDs returns the caller's resolved org ids. ok=false means the
// middleware was never mounted (callers must fail closed — treat as empty
// visibility, not as unfiltered); ok=true with an empty slice = the subject
// has no org membership (empty result).
func OrgScopeIDs(c *gin.Context) ([]uuid.UUID, bool) {
	raw, exists := c.Get(contextKeyOrgScopeIDs)
	if !exists {
		return nil, false
	}
	ids, ok := raw.([]uuid.UUID)
	if !ok {
		return nil, false
	}
	return ids, true
}

// OrgScopeFilter translates the org-scope triple into a repository filter:
// nil = unfiltered (platform admin), non-nil = the caller's own orgs, and a
// missing scope is an empty set — fail closed.
func OrgScopeFilter(c *gin.Context) []uuid.UUID {
	if OrgScopeAll(c) {
		return nil
	}
	ids, ok := OrgScopeIDs(c)
	if !ok {
		return []uuid.UUID{}
	}
	return ids
}
