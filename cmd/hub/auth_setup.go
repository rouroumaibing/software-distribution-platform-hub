package main

// BFF session layer wiring (AUTH-ARCHITECTURE.md). Kept in a dedicated file so
// cmd/hub/main.go stays a single call site — the session/auth/handler/middleware
// imports live here, not in main.go's import block.

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/auth"
	authhandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/auth/handler"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	permissionsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/session"
)

// groupIndexCache is the short-lived realm group index behind the membership
// refresh: ExpandMembership needs path→id resolution for ancestor groups, and
// re-listing the whole group tree per refresh would multiply KC load. One
// minute of staleness is harmless — the index only maps paths to ids, both
// stable between group edits, and group edits surface through the event
// poller / refresh anyway.
type groupIndexCache struct {
	mu    sync.Mutex
	index map[string]keycloak.Group
	at    time.Time
}

const groupIndexTTL = time.Minute

func (c *groupIndexCache) get(ctx context.Context, kc *keycloak.Client) (map[string]keycloak.Group, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.index != nil && time.Since(c.at) < groupIndexTTL {
		return c.index, nil
	}
	idx, err := kc.GroupIndex(ctx)
	if err != nil {
		return nil, err
	}
	c.index, c.at = idx, time.Now()
	return idx, nil
}

// setupBFFAuth wires the BFF session layer:
//   - AutoMigrate the sessions table
//   - session.Repository
//   - AuthHandler with the five pre-auth endpoints on /api/v1/auth/*
//   - session-cookie verification path on the Authenticator (highest priority,
//     AUTH-ARCHITECTURE §8; missing/expired cookie falls through to bearer)
//   - membership freshness (安全加固 B3): when the session's groups view is
//     older than the refresh TTL, the verifier re-resolves it from Keycloak
//     (direct memberships + ancestors, paths AND ids) and audits the diff
//
// Auth is unconditionally wired (config.Validate guarantees the issuer and the
// SA client secret), so this function always mounts the full session layer.
// The grant calls themselves take an explicit loginClientID, so the same
// SA-tuned Client serves both roles.
func setupBFFAuth(r *gin.Engine, gdb *gorm.DB, auth *middleware.Authenticator, kcAdmin *keycloak.Client, issuer, loginClientID, redirectURI string, loginMode auth.LoginModeService, audit *permissionsvc.AuditReporter) *authhandler.AuthHandler {
	if err := gdb.AutoMigrate(&session.Session{}); err != nil {
		applog.Fatalf("hub: session AutoMigrate: %v", err)
	}
	sessionRepo := session.NewRepository(gdb)
	secureCookie := strings.HasPrefix(issuer, "https://")
	authHandler := authhandler.NewAuthHandler(kcAdmin, sessionRepo, issuer, loginClientID, redirectURI, secureCookie, loginMode)

	idxCache := &groupIndexCache{}

	// Session-cookie → claims. The Authenticator's Middleware calls this first;
	// on error it falls through to the bearer/PAT paths.
	auth.SetSessionVerifier(func(req *http.Request) (middleware.SessionIdentity, error) {
		sid := session.ReadCookie(req)
		if sid == "" {
			return middleware.SessionIdentity{}, errors.New("no session cookie")
		}
		s, serr := sessionRepo.Get(req.Context(), sid)
		if serr != nil {
			return middleware.SessionIdentity{}, serr
		}
		// Membership freshness: bounded TTL instead of an 8h login snapshot.
		// Failures keep the cached view (availability) — the group event
		// poller covers pushes once KC is reachable again.
		fetch := func(ctx context.Context) ([]string, []string, error) {
			direct, gerr := kcAdmin.GetUserGroups(ctx, s.Subject)
			if gerr != nil {
				return nil, nil, gerr
			}
			idx, ierr := idxCache.get(ctx, kcAdmin)
			if ierr != nil {
				return nil, nil, ierr
			}
			paths, ids := keycloak.ExpandMembership(direct, idx)
			return paths, ids, nil
		}
		session.RefreshIfNeeded(req.Context(), s, fetch, sessionRepo, sessionRefreshAuditor{audit}, session.DefaultGroupsRefreshTTL)
		return middleware.SessionIdentity{
			Subject:  s.Subject,
			Username: s.Username,
			Groups:   s.GroupsList(),
			GroupIDs: s.GroupIDsList(),
		}, nil
	})

	// Pre-auth group: NO auth middleware (these endpoints are called before a
	// session exists). Mounted under /api/v1/auth to stay in the v1 namespace.
	authGroup := r.Group("/api/v1/auth")
	// 认证接口限流（O-34）：/api/v1/auth 注册在引擎根而非 main.go 的 api 组，
	// 全局 HUB_RATE_LIMIT_RPS 限流器覆盖不到 /auth/login。这里按同一组 env
	// 语义（默认 0 = 关闭）补挂同款 per-IP 令牌桶，防暴破覆盖面与 api 组一致。
	// 计数仍是单副本 in-memory（见 ratelimit.go 注记）。
	if rps := authRateLimitRPS(); rps > 0 {
		rl := middleware.NewRateLimit(rps, authRateLimitBurst(rps))
		go rl.StartSweeper(10 * time.Minute)
		authGroup.Use(rl.Handler())
	}
	authHandler.RegisterRoutes(authGroup)
	return authHandler
}

// authRateLimitRPS reads the same HUB_RATE_LIMIT_RPS budget config.Load
// applies to the api group (default 0 = limiter off).
func authRateLimitRPS() float64 {
	raw := os.Getenv("HUB_RATE_LIMIT_RPS")
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// authRateLimitBurst mirrors config.Load's default (2*rps+1) when
// HUB_RATE_LIMIT_BURST is unset.
func authRateLimitBurst(rps float64) int {
	raw := os.Getenv("HUB_RATE_LIMIT_BURST")
	if raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return int(rps*2) + 1
}

// sessionRefreshAuditor adapts the hub audit reporter to the session package
// (nil-safe: without a reporter the diff is only logged).
type sessionRefreshAuditor struct {
	reporter *permissionsvc.AuditReporter
}

func (a sessionRefreshAuditor) Record(entry permmodels.AuditLog) {
	if a.reporter != nil {
		a.reporter.Record(entry)
	}
}
