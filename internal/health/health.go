// Package healthz serves the Kubernetes probe endpoints.
//
// /healthz — liveness: process-only, no dependencies. Never touches the DB;
// a database outage must not trigger restart storms (liveness probes that
// fail on external dependencies are an anti-pattern: the crash loop makes
// the outage worse instead of routing traffic away).
//
// /readyz — readiness: gates traffic routing. Pings the database and returns
// 503 when it is unreachable, so the gateway's backend pool (HTTPRoute
// endpoints) drops this replica while it cannot serve — unlike the §6.3
// aggregate GET /api/v1/ops/health, which always answers 200 (degraded is
// reported in the envelope body) and sits behind the platform-permission
// middleware, so it cannot serve as a probe target.
//
// Both endpoints are unauthenticated and deliberately absent from the
// swagger surface, same as /metrics: they are infrastructure endpoints
// scraped by the kubelet, not API surface.
package health

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Live answers /healthz: the gin engine is up and serving. Body is plain
// text; kubelet probes only inspect the status code.
func Live(c *gin.Context) {
	c.String(http.StatusOK, "ok")
}

// Ready answers /readyz: the process can serve traffic, which for the Hub
// means the database accepts connections. 503 on ping failure so the probe
// (and through it the HTTPRoute backend pool) reflects real serviceability.
func Ready(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		sqlDB, err := db.DB()
		if err == nil {
			err = sqlDB.Ping()
		}
		if err != nil {
			c.String(http.StatusServiceUnavailable, "db unreachable")
			return
		}
		c.String(http.StatusOK, "ok")
	}
}
