package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// PAT scope enforcement (§6.4). A read-scoped personal access token must
// never reach a mutating route: Verify only answers "is this token alive",
// so the read/write split is enforced here, on the HTTP method. Session and
// JWT identities carry no PATScope and pass through untouched — this guard
// narrows PATs, it never widens anything else.
//
// Method gate semantics (read = safe methods): GET / HEAD / OPTIONS pass;
// everything else (POST / PUT / PATCH / DELETE) requires write scope. SSE
// streams and log reads are GETs, so read-scoped tokens keep their intended
// "consume the API" usefulness.

// contextKeyPATScope mirrors contextKeyClaims's programmatic-only contract;
// the scope travels inside keycloakClaims, this key is just the accessor.
const errPATScopeCode = 45

// RequirePATWriteScope rejects mutating requests whose presenting identity is
// a read-scoped PAT. Must run after Authenticator.Middleware.
func RequirePATWriteScope() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead || c.Request.Method == http.MethodOptions {
			c.Next()
			return
		}
		raw, exists := c.Get(contextKeyClaims)
		if !exists {
			c.Next()
			return
		}
		claims, ok := raw.(keycloakClaims)
		if !ok || claims.PATScope != "read" {
			c.Next()
			return
		}
		common.Fail(c, http.StatusForbidden,
			common.DomainErrorWithReasons(common.KindAuth, http.StatusForbidden, errPATScopeCode,
				"read-scoped token cannot write", "scope=read 的令牌仅可调用读接口（GET/HEAD），写操作需 scope=write"))
		c.Abort()
	}
}
