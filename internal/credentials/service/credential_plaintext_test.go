package service

import (
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/codec"
)

// plaintextWarnRecorder swaps the warning sink for a counter keyed by id.
type plaintextWarnRecorder struct {
	mu    sync.Mutex
	calls map[uuid.UUID]int
}

func recordPlaintextWarns(t *testing.T) *plaintextWarnRecorder {
	t.Helper()
	rec := &plaintextWarnRecorder{calls: map[uuid.UUID]int{}}
	orig := plaintextWarnf
	plaintextWarnf = func(format string, args ...any) {
		if id, ok := args[0].(uuid.UUID); ok {
			rec.mu.Lock()
			rec.calls[id]++
			rec.mu.Unlock()
		}
	}
	t.Cleanup(func() { plaintextWarnf = orig })
	return rec
}

// withCodecKey sets (or clears) CREDENTIAL_ENCRYPTION_KEY and resets the
// codec's cache and the per-row dedupe map so each case runs in isolation.
func withCodecKey(t *testing.T, key string) {
	t.Helper()
	if key == "" {
		os.Unsetenv("CREDENTIAL_ENCRYPTION_KEY")
		t.Cleanup(func() { os.Unsetenv("CREDENTIAL_ENCRYPTION_KEY") })
	} else {
		os.Setenv("CREDENTIAL_ENCRYPTION_KEY", key)
		t.Cleanup(func() { os.Unsetenv("CREDENTIAL_ENCRYPTION_KEY") })
	}
	codec.ResetForTest()
	warnedPlaintext = sync.Map{}
}

// TestWarnIfLegacyPlaintext_KeyedPlaintextWarnsOnce: with a key configured,
// a row without the ciphertext prefix warns exactly once no matter how many
// times it is read.
func TestWarnIfLegacyPlaintext_KeyedPlaintextWarnsOnce(t *testing.T) {
	withCodecKey(t, strings.Repeat("k", 32))
	rec := recordPlaintextWarns(t)

	id := uuid.New()
	warnIfLegacyPlaintext(id, "raw-kubeconfig-yaml")
	warnIfLegacyPlaintext(id, "raw-kubeconfig-yaml")
	warnIfLegacyPlaintext(id, "raw-kubeconfig-yaml")

	if got := rec.calls[id]; got != 1 {
		t.Fatalf("plaintext row under a configured key must warn exactly once, got %d", got)
	}
}

// TestWarnIfLegacyPlaintext_CiphertextIsSilent: an encrypted row never warns.
func TestWarnIfLegacyPlaintext_CiphertextIsSilent(t *testing.T) {
	withCodecKey(t, strings.Repeat("k", 32))
	rec := recordPlaintextWarns(t)

	enc, err := codec.Encrypt("secret")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	id := uuid.New()
	warnIfLegacyPlaintext(id, enc)
	if got := rec.calls[id]; got != 0 {
		t.Fatalf("ciphertext row must not warn, got %d", got)
	}
}

// TestWarnIfLegacyPlaintext_NoKeyIsSilent: without a key, plaintext is the
// documented dev mode and must not produce a warning on every read.
func TestWarnIfLegacyPlaintext_NoKeyIsSilent(t *testing.T) {
	withCodecKey(t, "")
	rec := recordPlaintextWarns(t)

	id := uuid.New()
	warnIfLegacyPlaintext(id, "raw-kubeconfig-yaml")
	if got := rec.calls[id]; got != 0 {
		t.Fatalf("no-key dev mode must not warn, got %d", got)
	}
}

// TestWarnIfLegacyPlaintext_EmptyValueIsSilent: an empty value (nothing
// stored yet) is not a legacy-plaintext row.
func TestWarnIfLegacyPlaintext_EmptyValueIsSilent(t *testing.T) {
	withCodecKey(t, strings.Repeat("k", 32))
	rec := recordPlaintextWarns(t)

	id := uuid.New()
	warnIfLegacyPlaintext(id, "")
	if got := rec.calls[id]; got != 0 {
		t.Fatalf("empty value must not warn, got %d", got)
	}
}
