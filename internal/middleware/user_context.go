package middleware

import (
	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
)

// contextKeySubject is the RBAC subject: the Keycloak `sub` claim. Per
// ACCOUNT-PERMISSION-MODEL §5.3 bindings key on `sub` (stable, immutable),
// never on a local row id — and since D3 hub keeps no user table at all
// (§2.2), it is the *only* identity key the system has.
const contextKeySubject = "auth.subject"

// contextKeyPreferredUsername is the display name, for audit trails.
const contextKeyPreferredUsername = "auth.preferredUsername"

// contextKeyGroups is where UserContext stashes the resolved Keycloak group
// memberships (empty when the token carries no groups); the RBAC middleware
// reads them via CurrentGroups(c) to apply §7 group inheritance.
const contextKeyGroups = "auth.groups"

// contextKeyGroupIDs carries the KC-group-id half of the identity
// (AuthzGroups/CurrentGroupIDs). Empty on the pure-JWT path.
const contextKeyGroupIDs = "auth.groupIDs"

// contextKeyOrgs is where UserContext stashes the org aliases parsed out of
// the `groups` claim via the `/org:<slug>` convention (D1 default carrier,
// §2.3). The ownership middleware reads them via CurrentOrgs(c) as the input
// to the §3 decision formula — this is the *only* consumer of the org
// dimension, which is why orgs are kept out of subject_id (§5.3).
const contextKeyOrgs = "auth.orgs"

// contextKeyOrgAdmins is where UserContext stashes the L2 org-admin dimension
// (ACCESS-CONTROL §1.2). The console's /org/dashboard guard reads it via
// CurrentOrgAdmins; it is frontend-only visibility input, never an
// authorization input (不动式①).
const contextKeyOrgAdmins = "auth.orgAdmins"

// OrgMembership is one resolved membership of the request's principals: the
// org slug and the role held in it. Declared here (not in org/repository) so
// middleware keeps no import on the org layer; main.go adapts the repository
// rows onto it at wiring time.
type OrgMembership struct {
	OrgSlug string
	Role    string
}

// OrgMembershipSource resolves the org memberships of a request's principals
// (token `sub` + group paths) from the hub-side relation table. hub owns the
// org dimension; the token is never re-derived into orgs when a source is
// wired (ACCESS-CONTROL §3).
type OrgMembershipSource interface {
	ResolveForSubjects(subjectIDs []string) ([]OrgMembership, error)
}

// UserContext must run after Authenticator.Middleware(). It turns the verified
// Keycloak claims into the things the §4 authorization chain needs: the RBAC
// subject (`sub`, §5.3), the display name (audit only) and the group / org
// dimensions (§7 / §3).
//
// The org dimension comes from the OrgMembershipSource when one is wired (the
// hub-side org_members relation table — the source of truth since orgs stopped
// being Keycloak carrier groups). Without a source (tests, pure-JWT wiring) it
// falls back to parsing the `groups` claim via the /org:<slug> convention
// (D1, §2.3) — the pre-relation-table behavior.
//
// It otherwise deliberately touches no database: the subject is read straight
// out of the token, so an authenticated request costs zero identity writes.
func UserContext() gin.HandlerFunc {
	return userContextWithOrgs(nil)
}

// UserContextWithOrgs is UserContext with the hub-side membership resolver
// wired. A resolver error degrades to the token-groups fallback (logged, never
// fatal): the org dimension feeds ownership/visibility, and a transient DB
// hiccup must not 500 every request.
func UserContextWithOrgs(src OrgMembershipSource) gin.HandlerFunc {
	return userContextWithOrgs(src)
}

func userContextWithOrgs(src OrgMembershipSource) gin.HandlerFunc {
	return func(c *gin.Context) {
		raw, exists := c.Get(contextKeyClaims)
		if !exists {
			// Defensive path for requests that never went through
			// Authenticator.Middleware — with auth unconditionally wired this
			// is unreachable in practice (unauthenticated requests are 401'd
			// there). No synthetic identity is ever stamped: the subject
			// stays unset (CurrentSubject reports false) and downstream RBAC
			// guards treat the request as anonymous.
			c.Set(contextKeyOrgs, []string(nil))
			c.Next()
			return
		}
		claims, ok := raw.(keycloakClaims)
		if !ok {
			// Defensive path for a foreign type under the claims key — the
			// only writer is Authenticator.Middleware, so this is unreachable
			// in practice; degrade to the anonymous shape instead of panicking.
			c.Set(contextKeyOrgs, []string(nil))
			c.Next()
			return
		}

		c.Set(contextKeySubject, claims.Subject)
		c.Set(contextKeyPreferredUsername, claims.PreferredUsername)
		c.Set(contextKeyGroups, claims.Groups)
		c.Set(contextKeyGroupIDs, claims.GroupIDs)

		orgs, orgAdmins := resolveOrgDimensions(src, claims)
		c.Set(contextKeyOrgs, orgs)
		c.Set(contextKeyOrgAdmins, orgAdmins)
		c.Next()
	}
}

// resolveOrgDimensions computes the orgs / orgAdmins context values. With a
// source: the relation table is the only input (subject sub + group paths —
// the same ids the bindings and the membership rows key on). Without one (or
// on resolver error): the legacy token-groups parse.
func resolveOrgDimensions(src OrgMembershipSource, claims keycloakClaims) (orgs []string, orgAdmins []string) {
	if src == nil {
		return service.OrgsFromGroups(claims.Groups), claims.OrgAdmins
	}
	subjects := make([]string, 0, len(claims.Groups)+1)
	if claims.Subject != "" {
		subjects = append(subjects, claims.Subject)
	}
	subjects = append(subjects, claims.Groups...)
	rows, err := src.ResolveForSubjects(subjects)
	if err != nil {
		logger.Warnf("auth: org membership resolve failed, falling back to token groups: %v", err)
		return service.OrgsFromGroups(claims.Groups), claims.OrgAdmins
	}
	seen := map[string]struct{}{}
	for _, r := range rows {
		if r.OrgSlug == "" {
			continue
		}
		if _, dup := seen[r.OrgSlug]; dup {
			continue
		}
		seen[r.OrgSlug] = struct{}{}
		orgs = append(orgs, r.OrgSlug)
		if r.Role == "admin" {
			orgAdmins = append(orgAdmins, r.OrgSlug)
		}
	}
	return orgs, orgAdmins
}

// CurrentSubject reads the RBAC subject (the Keycloak `sub`). Returns "",
// false if UserContext hasn't run or the token carried an empty `sub`. This
// is the single identity key in the system: bindings, ownership rows and
// every audit stamp resolve from it (§5.3).
func CurrentSubject(c *gin.Context) (string, bool) {
	raw, exists := c.Get(contextKeySubject)
	if !exists {
		return "", false
	}
	s, ok := raw.(string)
	return s, ok && s != ""
}

// CurrentPreferredUsername reads the display name set by UserContext ("" when
// absent). Used for audit entries only — never as a key.
func CurrentPreferredUsername(c *gin.Context) string {
	raw, exists := c.Get(contextKeyPreferredUsername)
	if !exists {
		return ""
	}
	s, _ := raw.(string)
	return s
}

// CurrentGroups reads the Keycloak group memberships set by UserContext.
// Returns nil when the token carries no groups. Display-facing consumers
// (userinfo) use this; authorization call sites use AuthzGroups.
func CurrentGroups(c *gin.Context) []string {
	raw, exists := c.Get(contextKeyGroups)
	if !exists {
		return nil
	}
	groups, ok := raw.([]string)
	if !ok {
		return nil
	}
	return groups
}

// AuthzGroups is the authorization-view group list: the Keycloak group ids
// the session layer resolved for the subject. Bindings are id-keyed, so
// group paths — the token's display names — are not an authorization input
// and never appear here. A request that authenticated without a session
// (bearer JWT, PAT, run token) therefore carries no group identity: its
// group grants do not apply, exactly like a PAT's. Display consumers stay
// on CurrentGroups.
func AuthzGroups(c *gin.Context) []string {
	return CurrentGroupIDs(c)
}

// CurrentGroupIDs reads the KC group ids set by UserContext (session path
// only; nil on the pure-JWT path).
func CurrentGroupIDs(c *gin.Context) []string {
	raw, exists := c.Get(contextKeyGroupIDs)
	if !exists {
		return nil
	}
	ids, ok := raw.([]string)
	if !ok {
		return nil
	}
	return ids
}

// CurrentOrgs reads the org aliases (no `/org:` prefix) derived from the
// token's groups claim. Returns nil when the subject belongs to no
// organization — which includes the current realm, where no `/org:<slug>`
// groups exist yet. Note this is NOT the same as an error: the ownership
// decision treats "no orgs" as a normal state (§3).
func CurrentOrgs(c *gin.Context) []string {
	raw, exists := c.Get(contextKeyOrgs)
	if !exists {
		return nil
	}
	orgs, ok := raw.([]string)
	if !ok {
		return nil
	}
	return orgs
}

// CurrentOrgAdmins reads the L2 org-admin dimension (the org names the subject
// administers) parsed from the `org_admin` token claim (ACCESS-CONTROL §1.2).
// Returns nil when the subject administers no organization — a normal state,
// not an error. Frontend-only visibility input (不动式①); never used as an
// authorization key.
func CurrentOrgAdmins(c *gin.Context) []string {
	raw, exists := c.Get(contextKeyOrgAdmins)
	if !exists {
		return nil
	}
	admins, ok := raw.([]string)
	if !ok {
		return nil
	}
	return admins
}
