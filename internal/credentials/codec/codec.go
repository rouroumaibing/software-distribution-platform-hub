// Package codec encrypts credential secret values at rest.
//
// Why this exists (steelman, 2026-09-23): Credential.Value holds high-value
// secrets (kubeconfig / ssh key / password). Storing them as plaintext in the
// DB means anyone with DB read access (a SQL injection, a leaked backup, a
// Shared dev cluster) gets every cluster credential. AES-GCM with a key from
// CREDENTIAL_ENCRYPTION_KEY is a standard, dependency-free envelope that needs
// no new infra (no Vault, no client-go — the hub has neither).
//
// Why not "store only a reference name" (false-steelman): that needs an
// external secret store this project does not run. So envelope encryption in
// the DB column is the pragmatic middle ground.
//
// Reversibility (the plan's "可逆方案" requirement):
//   - Encryption is purely a storage detail, encapsulated in the service layer.
//     In memory the model always holds plaintext; only the persisted column is
//     ciphertext.
//   - The ciphertext is prefixed "enc:v1:" so plaintext and ciphertext rows
//     coexist. Decrypt treats any value WITHOUT the prefix as plaintext, so
//     turning encryption on later never breaks existing rows, and turning it
//     off (or losing the column) degrades to plaintext rather than corrupting
//     data.
//   - No key configured (dev) => store plaintext with a one-time warning.
//     Symmetric: with no key, decrypt returns the stored value as-is.
//
// Trade-off: if a key IS configured and later lost, encrypted rows are
// unrecoverable. That is inherent to encryption; the key is an operational
// secret the deployer must back up (documented in KEYCLOAK.md / values).
package codec

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
)

const prefix = "enc:v1:"

var (
	key     []byte
	keyOnce sync.Once
	// warned gates the one-time plaintext-mode log; atomic so concurrent
	// Encrypt/Decrypt calls on the hot path cannot race the flag.
	warned atomic.Bool
	// fatalf is the process-exit hook for a misconfigured key. A variable so
	// tests can observe the failure without taking the test binary down.
	fatalf = applog.Fatalf
)

// ResetForTest clears the cached key so the next Key() re-reads the
// environment. Exported for cross-package tests (the credential service's
// tests need to exercise both the keyed and the no-key code paths); it is a
// no-op for production callers, who never call it.
func ResetForTest() {
	key = nil
	keyOnce = sync.Once{}
	warned.Store(false)
}

// Key returns the configured encryption key (raw bytes; 16/24/32 => AES-128/
// 192/256). An empty result means encryption is disabled (dev / no secret
// configured). Read once and cached so a hot path never re-reads the
// environment.
//
// A configured key of an unsupported length is a deployment error, not a
// runtime condition: every Encrypt would fail, and since sessions and
// Keycloak tokens go through this codec too, that means nobody could log in.
// Fail the process at first use with a message that names the fix.
func Key() []byte {
	keyOnce.Do(func() {
		raw := os.Getenv("CREDENTIAL_ENCRYPTION_KEY")
		if raw == "" {
			return
		}
		switch n := len(raw); n {
		case 16, 24, 32:
			key = []byte(raw)
		default:
			// crypto/aes accepts exactly 16 / 24 / 32 bytes. The most common
			// way to get here is "openssl rand -hex 32" (64 hex chars) after a
			// guide said "32 bytes" — say so instead of a bare length error.
			fatalf("credentials: CREDENTIAL_ENCRYPTION_KEY has %d bytes; AES needs exactly 16, 24 or 32 (for 32 printable bytes: openssl rand -base64 48 | cut -c1-32)", n)
		}
	})
	return key
}

// Encrypt returns the ciphertext form of plaintext. With no key configured it
// returns plaintext unchanged (dev mode) after logging a one-time warning.
func Encrypt(plaintext string) (string, error) {
	k := Key()
	if len(k) == 0 {
		if warned.CompareAndSwap(false, true) {
			applog.Warnf("credentials: CREDENTIAL_ENCRYPTION_KEY not set — storing credential value in plaintext (dev mode)")
		}
		return plaintext, nil
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// IsEncrypted reports whether a stored value carries the ciphertext prefix.
// The service layer uses it to surface legacy plaintext rows: Decrypt passes
// such values through unchanged by design, so without this check a row
// written before encryption was enabled (or while the key was missing) stays
// plaintext forever with nothing in the logs to say so.
func IsEncrypted(stored string) bool {
	return strings.HasPrefix(stored, prefix)
}

// Decrypt reverses Encrypt. A value without the prefix is treated as plaintext
// (legacy / dev row) and returned unchanged, so mixed storage is safe.
func Decrypt(stored string) (string, error) {
	if !strings.HasPrefix(stored, prefix) {
		return stored, nil
	}
	k := Key()
	if len(k) == 0 {
		return "", errors.New("credentials: cannot decrypt — CREDENTIAL_ENCRYPTION_KEY not set")
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, prefix))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(b) < ns {
		return "", errors.New("credentials: ciphertext too short")
	}
	nonce, ct := b[:ns], b[ns:]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}
