// Package runtoken mints and verifies the per-run short-lived JWT
// (SDP_RUN_TOKEN, runner-auth.md §3): the "job identity" tier of the
// two-tier machine identity model. The long-lived carrier tier is the
// target enrollment credential (ADR-0001) that authenticates the WS
// channel; the run token rides that trusted channel inside
// ApplyPipelineRunPayload and is injected into Job pods as an env var.
//
// Shape: "sdp_run_" + compact HS256 JWT. The prefix routes the bearer into
// the run-token verification chain (middleware/auth.go), the same pattern
// the §6.4 PAT prefix uses — a Keycloak JWT can never collide because
// verification is key + aud + typ bound, and KC tokens never carry the
// prefix.
//
// Authorization is NOT in the token (GitLab model, runner-auth.md §3): the
// claims carry identity + lifetime only; the authorized key set is resolved
// hub-side from the run's declared produces/consumes. Revocation is
// phase-based: a run reaching any terminal phase makes its token dead at
// the signing endpoints regardless of exp — instant revocation beats a
// purely stateless design.
package runtoken

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Prefix routes a bearer token into the run-token verification chain.
const Prefix = "sdp_run_"

// Audience bounds the token to the artifact machine-flow surface. A run
// token must never authenticate anything else (enforced by
// middleware.RunTokenScopeGuard).
const Audience = "sdp-artifact"

// DefaultTTL is the token lifetime. Deliberately long relative to the URL
// expiry (15m): dispatch jobs are durable and may be redelivered to an
// offline runner hours later, and retried/requeued runs re-deliver the same
// token. The real revocation bound is phase-based (terminal run ⇒ dead
// token), not exp — the same stance GitLab takes ("valid only while the job
// runs", enforced server-side).
const DefaultTTL = 24 * time.Hour

var (
	ErrBadPrefix    = errors.New("runtoken: not a run token (missing " + Prefix + " prefix)")
	ErrMalformed    = errors.New("runtoken: malformed run token")
	ErrBadAudience  = errors.New("runtoken: wrong audience")
	ErrExpired      = errors.New("runtoken: token expired")
	ErrBadSignature = errors.New("runtoken: signature mismatch")
)

// Claims is the verified identity inside a run token. Authorization data is
// deliberately absent (runner-auth.md §3: GitLab model — the key scope is
// resolved from the run row, never from the token).
type Claims struct {
	RunID     string `json:"runID"`
	Subject   string `json:"sub"`
	Audience  string `json:"aud"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	JTI       string `json:"jti"`
}

// Minter mints run tokens with an HMAC-SHA256 secret.
type Minter struct {
	secret []byte
	ttl    time.Duration
}

func NewMinter(secret []byte, ttl time.Duration) *Minter {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Minter{secret: secret, ttl: ttl}
}

// Mint returns "sdp_run_<jwt>" for one pipeline run.
func (m *Minter) Mint(runID uuid.UUID, now time.Time) (string, error) {
	if len(m.secret) == 0 {
		return "", errors.New("runtoken: no signing secret configured")
	}
	claims := map[string]any{
		"sub":   "run:" + runID.String(),
		"runID": runID.String(),
		"aud":   Audience,
		"typ":   "sdp_run",
		"iat":   now.Unix(),
		"exp":   now.Add(m.ttl).Unix(),
		"jti":   uuid.NewString(),
	}
	signed, err := signJWT(m.secret, claims)
	if err != nil {
		return "", err
	}
	return Prefix + signed, nil
}

// Verify parses and verifies a "sdp_run_"-prefixed token. Signature, audience
// and expiry are all enforced; the caller additionally checks the run phase
// (terminal ⇒ dead) when authorizing endpoint use.
func (m *Minter) Verify(raw string, now time.Time) (*Claims, error) {
	if !strings.HasPrefix(raw, Prefix) {
		return nil, ErrBadPrefix
	}
	payload, err := verifyJWT(m.secret, strings.TrimPrefix(raw, Prefix))
	if err != nil {
		return nil, err
	}
	var c Claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, ErrMalformed
	}
	if c.Audience != Audience {
		return nil, ErrBadAudience
	}
	if c.ExpiresAt > 0 && c.ExpiresAt <= now.Unix() {
		return nil, ErrExpired
	}
	return &c, nil
}

// --- minimal compact-JWT (HS256) --------------------------------------------
//
// Hand-rolled instead of pulling a JWT dependency: the surface used is one
// algorithm, fixed header, HMAC verify in constant time. ~60 lines with no
// transitive dependencies, vs golang-jwt for one code path.

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func signJWT(secret []byte, claims map[string]any) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := b64url(body)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(header + "." + payload))
	return header + "." + payload + "." + b64url(mac.Sum(nil)), nil
}

func verifyJWT(secret []byte, token string) ([]byte, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, ErrMalformed
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	want := mac.Sum(nil)
	got, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(want, got) {
		return nil, ErrBadSignature
	}
	// Header is fixed-shape: pin it so an attacker cannot swap the alg.
	hdr, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || string(hdr) != `{"alg":"HS256","typ":"JWT"}` {
		return nil, ErrMalformed
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrMalformed
	}
	return payload, nil
}

// DeriveSecret returns the run-token signing secret: the explicit
// RUN_TOKEN_SECRET wins, then the artifact-store signing secret (the same
// hub-process trust anchor), then nil — callers decide the fallback (dev
// random-per-boot with a warning, prod fail-fast).
func DeriveSecret(runTokenSecret, signSecret string) []byte {
	if runTokenSecret != "" {
		return []byte(runTokenSecret)
	}
	if signSecret != "" {
		return []byte(signSecret)
	}
	return nil
}

// RandomSecret generates a per-boot random secret (dev fallback).
func RandomSecret() ([]byte, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, fmt.Errorf("runtoken: random secret: %w", err)
	}
	return []byte(id.String()), nil
}
