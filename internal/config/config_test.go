package config

import (
	"strings"
	"testing"
)

func TestValidateRequiresIssuerAndAdminSecret(t *testing.T) {
	t.Setenv("KEYCLOAK_ISSUER", "")
	t.Setenv("KEYCLOAK_ADMIN_CLIENT_SECRET", "")
	t.Setenv("SDP_AUTH_MODE", "")
	t.Setenv("ARTIFACT_STORE_DRIVER", "")
	t.Setenv("HUB_AUDIT_LOG_RETENTION_DAYS", "")
	t.Setenv("HUB_RATE_LIMIT_RPS", "")
	t.Setenv("HUB_RATE_LIMIT_BURST", "")
	t.Setenv("HUB_CORS_ORIGINS", "")

	cfg := Load()
	if got := cfg.EffectiveAuthMode(); got != AuthModeOIDC {
		t.Fatalf("auth mode must always be oidc, got %q", got)
	}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("empty Keycloak settings must fail validation (fail-closed)")
	}
	if !strings.Contains(err.Error(), "KEYCLOAK_ISSUER") ||
		!strings.Contains(err.Error(), "KEYCLOAK_ADMIN_CLIENT_SECRET") {
		t.Fatalf("validation must name both required settings, got %v", err)
	}
}

func TestValidateAcceptsFullKeycloakSettings(t *testing.T) {
	t.Setenv("KEYCLOAK_ISSUER", "https://issuer.example/realms/sdp")
	t.Setenv("KEYCLOAK_ADMIN_CLIENT_SECRET", "sdp-backend-secret")
	t.Setenv("SDP_AUTH_MODE", "")
	t.Setenv("HUB_AUDIT_LOG_RETENTION_DAYS", "")
	t.Setenv("HUB_RATE_LIMIT_RPS", "")
	t.Setenv("HUB_RATE_LIMIT_BURST", "")
	t.Setenv("HUB_CORS_ORIGINS", "")

	cfg := Load()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("full Keycloak settings must validate, got %v", err)
	}
}

func TestLoadExplicitOIDCModeAndStrictParsing(t *testing.T) {
	t.Setenv("KEYCLOAK_ISSUER", "https://issuer.example/realms/sdp")
	t.Setenv("KEYCLOAK_ADMIN_CLIENT_SECRET", "sdp-backend-secret")
	t.Setenv("SDP_AUTH_MODE", "oidc")
	t.Setenv("HUB_AUDIT_LOG_RETENTION_DAYS", "not-an-int")
	t.Setenv("HUB_RATE_LIMIT_RPS", "4")
	t.Setenv("HUB_RATE_LIMIT_BURST", "")
	t.Setenv("HUB_CORS_ORIGINS", " https://a.example , https://b.example ")

	cfg := Load()
	if got := cfg.EffectiveAuthMode(); got != AuthModeOIDC {
		t.Fatalf("explicit oidc mode must be kept, got %q", got)
	}
	if cfg.AuditLogRetentionDays != 0 {
		t.Fatal("malformed int must fall back to default")
	}
	if cfg.RateLimitBurst != 9 {
		t.Fatalf("burst default should be 2*rps+1=9, got %d", cfg.RateLimitBurst)
	}
	if len(cfg.CORSOrigins) != 2 || cfg.CORSOrigins[0] != "https://a.example" {
		t.Fatalf("CORS origins should be trimmed and split, got %v", cfg.CORSOrigins)
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "HUB_AUDIT_LOG_RETENTION_DAYS") {
		t.Fatalf("malformed int must fail validation, got %v", err)
	}
}

func TestValidateRejectsUnknownAuthMode(t *testing.T) {
	t.Setenv("KEYCLOAK_ISSUER", "https://issuer.example/realms/sdp")
	t.Setenv("KEYCLOAK_ADMIN_CLIENT_SECRET", "sdp-backend-secret")
	t.Setenv("SDP_AUTH_MODE", "sso")
	cfg := Load()
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "SDP_AUTH_MODE") {
		t.Fatalf("unknown mode must fail validation, got %v", err)
	}
}
