package service

import (
	"fmt"
	"sync"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/codec"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/repository"
)

type CredentialService struct {
	repo *repository.CredentialRepository
}

func NewCredentialService(repo *repository.CredentialRepository) *CredentialService {
	return &CredentialService{repo: repo}
}

// warnedPlaintext dedupes the legacy-plaintext warning per credential id so a
// hot read path does not flood the log with the same row on every request.
var warnedPlaintext sync.Map

// plaintextWarnf is the sink for the legacy-plaintext warning; a variable so
// tests can assert on it without capturing klog output.
var plaintextWarnf = applog.Warnf

// warnIfLegacyPlaintext logs once per row when a key IS configured but the
// stored value has no ciphertext prefix. That combination means the row was
// written before the key existed and will never be re-encrypted on its own:
// Decrypt passes it through, so a metadata-only edit keeps it plaintext too.
// Re-writing the credential's value through the API is what upgrades it.
// With no key configured plaintext is the documented dev mode — not a warning.
func warnIfLegacyPlaintext(id uuid.UUID, stored string) {
	if len(codec.Key()) == 0 || codec.IsEncrypted(stored) || stored == "" {
		return
	}
	if _, loaded := warnedPlaintext.LoadOrStore(id, struct{}{}); loaded {
		return
	}
	plaintextWarnf("credentials: %s is stored without encryption (written before CREDENTIAL_ENCRYPTION_KEY was set); re-save its value to encrypt it at rest", id)
}

// Create encrypts the secret value at rest before persisting. With no
// encryption key configured (dev), the value is stored plaintext (codec's
// documented fallback) — no data is lost either way.
func (s *CredentialService) Create(in *models.Credential) error {
	enc, err := codec.Encrypt(in.Value)
	if err != nil {
		return err
	}
	in.Value = enc
	return s.repo.Create(in)
}

func (s *CredentialService) Get(id uuid.UUID) (*models.Credential, error) {
	c, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	if c != nil {
		warnIfLegacyPlaintext(c.ID, c.Value)
		// Best-effort decrypt: an undecryptable row (e.g. key rotated away)
		// is kept as-is rather than failing the whole read.
		if dec, derr := codec.Decrypt(c.Value); derr == nil {
			c.Value = dec
		}
	}
	return c, nil
}

// Update encrypts the incoming value. An empty input value means "keep the
// current secret" — implemented as a read-before-write so an edit that only
// changes metadata (name/type/scope) never wipes the stored credential. The
// console never receives the plaintext value (Credential.Value is json:"-"),
// so it cannot resend it; this makes metadata-only edits safe (T-U8 凭据管理 UI).
func (s *CredentialService) Update(id uuid.UUID, in *models.Credential) error {
	if in.Value != "" {
		enc, err := codec.Encrypt(in.Value)
		if err != nil {
			return err
		}
		in.Value = enc
	} else {
		cur, err := s.repo.GetByID(id)
		if err != nil {
			return err
		}
		if cur == nil {
			return common.ErrNotFound.WithError(fmt.Errorf("credential %s not found", id))
		}
		in.Value = cur.Value
	}
	in.ID = id
	return s.repo.Update(in)
}

func (s *CredentialService) Delete(id uuid.UUID) error { return s.repo.Delete(id) }

// ListByScope decrypts each row's value in memory so callers always see
// plaintext; the persisted column stays ciphertext.
func (s *CredentialService) ListByScope(scope, scopeID string, p common.Pagination) ([]models.Credential, int64, error) {
	items, total, err := s.repo.ListByScope(scope, scopeID, p)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		warnIfLegacyPlaintext(items[i].ID, items[i].Value)
		if dec, derr := codec.Decrypt(items[i].Value); derr == nil {
			items[i].Value = dec
		}
	}
	return items, total, nil
}
