// Package auth holds cross-cutting authentication configuration the BFF session
// layer and the realm-settings admin surface share (AUTH-ARCHITECTURE §2).
//
// The protocol-layer login mode (default | keycloak, mutually exclusive, default
// default) is stored in the hub DB — not a k8s ConfigMap — so the hub can switch
// it at runtime through an admin endpoint without a kube client. The chart seeds
// the initial value via env (LOGIN_MODE); the value then lives in the DB.
package auth

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/platform"
)

const loginModeKey = "auth.loginMode"

// DefaultLoginMode is the mode used when no DB row exists yet (first boot).
const DefaultLoginMode = "default"

// LoginModeService reads/writes the protocol-layer login mode. The hub is the
// authority; Keycloak is only the identity store.
type LoginModeService interface {
	Get(ctx context.Context) (string, error)
	Set(ctx context.Context, mode string) error
}

// SettingLoginMode is a DB-backed LoginModeService. It reads Postgres on every
// call with no in-memory cache: the only callers are the pre-auth /auth/config
// endpoint and the realm-settings admin surface (both low-frequency), the
// lookup is an indexed single-row read, and a per-replica cache would leave
// the other replicas serving a stale mode forever after an admin switch (no
// shared invalidation bus exists in this deployment shape).
type SettingLoginMode struct {
	store platform.SettingStore
	seed  string
}

// NewSettingLoginMode builds the service. seed is used only when no row exists
// yet; an empty seed falls back to DefaultLoginMode.
func NewSettingLoginMode(store platform.SettingStore, seed string) *SettingLoginMode {
	if seed == "" {
		seed = DefaultLoginMode
	}
	return &SettingLoginMode{store: store, seed: seed}
}

// Get returns the DB row value, else the seed.
func (s *SettingLoginMode) Get(ctx context.Context) (string, error) {
	v, err := s.store.Get(loginModeKey)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return s.seed, nil
	}
	if err != nil {
		return "", err
	}
	if v == "" {
		v = s.seed
	}
	return v, nil
}

// Set validates and persists the mode.
func (s *SettingLoginMode) Set(ctx context.Context, mode string) error {
	if mode != "default" && mode != "keycloak" {
		return fmt.Errorf("auth: invalid login mode %q (want default|keycloak)", mode)
	}
	return s.store.Put(loginModeKey, mode)
}
