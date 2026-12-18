package codec

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	os.Setenv("CREDENTIAL_ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef") // 32 bytes
	defer os.Unsetenv("CREDENTIAL_ENCRYPTION_KEY")
	// reset cached key so the env change takes effect
	ResetForTest()

	plain := "kubeconfig-secret-value-12345"
	c, err := Encrypt(plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if !strings.HasPrefix(c, prefix) {
		t.Fatalf("expected ciphertext prefix, got %q", c)
	}
	if c == plain {
		t.Fatalf("ciphertext must not equal plaintext")
	}
	got, err := Decrypt(c)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if got != plain {
		t.Fatalf("round-trip mismatch: got %q want %q", got, plain)
	}
}

func TestNoKeyStoresPlaintext(t *testing.T) {
	os.Unsetenv("CREDENTIAL_ENCRYPTION_KEY")
	ResetForTest()

	c, err := Encrypt("hello")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if c != "hello" {
		t.Fatalf("without a key, value should be stored plaintext, got %q", c)
	}
	got, err := Decrypt(c)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if got != "hello" {
		t.Fatalf("decrypt of plaintext should return as-is, got %q", got)
	}
}

func TestDecryptLegacyPlaintextIsNoOp(t *testing.T) {
	// A value stored before encryption (no prefix) must survive decrypt.
	got, err := Decrypt("old-plaintext-secret")
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if got != "old-plaintext-secret" {
		t.Fatalf("legacy plaintext must pass through, got %q", got)
	}
}

func TestDifferentNonceEachCall(t *testing.T) {
	os.Setenv("CREDENTIAL_ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef")
	defer os.Unsetenv("CREDENTIAL_ENCRYPTION_KEY")
	ResetForTest()

	a, _ := Encrypt("same")
	b, _ := Encrypt("same")
	if a == b {
		t.Fatalf("two encryptions of the same plaintext must differ (random nonce)")
	}
}

func TestDecryptWrongKeyFails(t *testing.T) {
	os.Setenv("CREDENTIAL_ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef")
	ResetForTest()
	c, _ := Encrypt("secret")
	// now "lose" the key and supply a different one
	os.Setenv("CREDENTIAL_ENCRYPTION_KEY", "abcdef0123456789abcdef0123456789")
	ResetForTest()
	if _, err := Decrypt(c); err == nil {
		t.Fatalf("decrypt with wrong key must fail")
	}
}

// resetKey clears the cached key so the next Key() re-reads the environment.
func resetKey() {
	ResetForTest()
}

// TestKeyRejectsUnsupportedLengthFatals: a configured key of the wrong
// byte length must fail the process at first use, not surface later as a
// cryptic Encrypt error on every credential write and every login (session
// cookies and Keycloak tokens share this codec).
func TestKeyRejectsUnsupportedLengthFatals(t *testing.T) {
	for _, n := range []int{1, 15, 33, 64} {
		t.Run(fmt.Sprintf("len_%d", n), func(t *testing.T) {
			os.Setenv("CREDENTIAL_ENCRYPTION_KEY", strings.Repeat("k", n))
			defer os.Unsetenv("CREDENTIAL_ENCRYPTION_KEY")
			resetKey()

			var got string
			orig := fatalf
			fatalf = func(format string, args ...any) { got = fmt.Sprintf(format, args...) }
			defer func() { fatalf = orig }()

			Key()
			if got == "" {
				t.Fatalf("key of %d bytes must trigger the fatal hook", n)
			}
			// The message must name the length actually seen and the fix, so
			// an operator reading the startup log can correct it in one go.
			if !strings.Contains(got, fmt.Sprintf("%d bytes", n)) || !strings.Contains(got, "openssl rand -base64 48") {
				t.Fatalf("fatal message must report the length and the fix, got %q", got)
			}
		})
	}
}

// TestKeyAcceptsAesLengths: 16 / 24 / 32 are all valid AES key sizes; each
// must produce a working round trip rather than being rejected.
func TestKeyAcceptsAesLengths(t *testing.T) {
	for _, n := range []int{16, 24, 32} {
		t.Run(fmt.Sprintf("len_%d", n), func(t *testing.T) {
			os.Setenv("CREDENTIAL_ENCRYPTION_KEY", strings.Repeat("k", n))
			defer os.Unsetenv("CREDENTIAL_ENCRYPTION_KEY")
			resetKey()

			var got string
			orig := fatalf
			fatalf = func(format string, args ...any) { got = fmt.Sprintf(format, args...) }
			defer func() { fatalf = orig }()

			if len(Key()) != n {
				t.Fatalf("key of %d bytes must be accepted, got %d", n, len(Key()))
			}
			c, err := Encrypt("secret")
			if err != nil || got != "" {
				t.Fatalf("Encrypt with %d-byte key: err=%v fatal=%q", n, err, got)
			}
			if p, err := Decrypt(c); err != nil || p != "secret" {
				t.Fatalf("round trip with %d-byte key: %q err=%v", n, p, err)
			}
		})
	}
}
