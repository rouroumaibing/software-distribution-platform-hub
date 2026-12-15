package runtoken

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMintVerifyRoundTrip(t *testing.T) {
	m := NewMinter([]byte("test-secret"), 0)
	now := time.Now()
	runID := uuid.New()

	raw, err := m.Mint(runID, now)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !hasPrefix(raw) {
		t.Fatalf("token %q lacks %q prefix", raw, Prefix)
	}
	c, err := m.Verify(raw, now)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.RunID != runID.String() {
		t.Fatalf("runID = %q, want %q", c.RunID, runID.String())
	}
	if c.Audience != Audience {
		t.Fatalf("aud = %q, want %q", c.Audience, Audience)
	}
	if c.Subject != "run:"+runID.String() {
		t.Fatalf("sub = %q", c.Subject)
	}
}

func hasPrefix(raw string) bool { return len(raw) > len(Prefix) && raw[:len(Prefix)] == Prefix }

func TestVerifyRejects(t *testing.T) {
	m := NewMinter([]byte("test-secret"), 0)
	now := time.Now()
	runID := uuid.New()
	raw, err := m.Mint(runID, now)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	if _, err := m.Verify(raw, now.Add(DefaultTTL+time.Minute)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired verify err = %v, want ErrExpired", err)
	}
	if _, err := m.Verify(raw+"x", now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered verify err = %v, want ErrBadSignature", err)
	}
	other := NewMinter([]byte("other-secret"), 0)
	if _, err := other.Verify(raw, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("cross-secret verify err = %v, want ErrBadSignature", err)
	}
	if _, err := m.Verify("eyJhbGciOiJIUzI1NiJ9.fake.sig", now); !errors.Is(err, ErrBadPrefix) {
		t.Fatalf("plain JWT verify err = %v, want ErrBadPrefix (KC collision guard)", err)
	}

	// alg-swap: header must stay pinned to HS256.
	jwt := raw[len(Prefix):]
	swapped := `{"alg":"none","typ":"JWT"}` + jwt[strings.IndexByte(jwt, '.'):]
	if _, err := m.Verify(Prefix+swapped, now); err == nil {
		t.Fatalf("alg-swap token accepted")
	}
}

func TestDeriveSecretPrecedence(t *testing.T) {
	if DeriveSecret("a", "b") == nil || string(DeriveSecret("a", "b")) != "a" {
		t.Fatal("explicit secret must win")
	}
	if string(DeriveSecret("", "b")) != "b" {
		t.Fatal("sign secret must be the fallback")
	}
	if DeriveSecret("", "") != nil {
		t.Fatal("no secrets must return nil (caller decides fallback)")
	}
}

func TestRandomSecretNonEmpty(t *testing.T) {
	s, err := RandomSecret()
	if err != nil || len(s) == 0 {
		t.Fatalf("RandomSecret: %v", err)
	}
}
