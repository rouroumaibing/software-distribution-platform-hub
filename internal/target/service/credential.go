package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// ErrEnrollTokenInvalid reports a one-time enroll token that cannot be
// consumed (unknown / expired / already burned / name mismatch). The gateway
// answers every failure with a uniform 401.
var ErrEnrollTokenInvalid = errors.New("enroll token invalid or already used")

// ConsumeEnrollToken trades a one-time enroll token (issued by
// GenerateEnrollToken, carried in the join bundle) for a per-target gateway
// credential — the hub-side half of WS state ② in
// STEELMAN-ADR2-LEFTOVERS §7. Single-use and expiry are enforced atomically
// in the repository's conditional UPDATE; expectName, when non-empty,
// asserts the token is being presented under its own target's name.
func (s *TargetService) ConsumeEnrollToken(token, expectName string) (*models.Target, string, error) {
	if token == "" {
		return nil, "", ErrEnrollTokenInvalid
	}
	cred, err := newRunnerCredential()
	if err != nil {
		return nil, "", err
	}
	tg, err := s.repo.BurnEnrollToken(token, cred, expectName)
	if err != nil {
		return nil, "", ErrEnrollTokenInvalid
	}
	return tg, cred, nil
}

// GetByCredential resolves a target by its per-target gateway credential —
// the identity source for WS state ③ dials (§7); X-Target-Name is only a
// consistency assertion at the caller.
func (s *TargetService) GetByCredential(cred string) (*models.Target, error) {
	if cred == "" {
		return nil, ErrEnrollTokenInvalid
	}
	return s.repo.GetByCredential(cred)
}

// GetByCredentialGrace resolves a credential against both live columns
// (runner_credential, then the rotation grace column credential_prev).
// gracePrev=true means the runner authenticated with its previous credential
// — one rotation behind — and the caller must re-push the newest credential
// right after the handshake (RUNNER-ENROLL-ONLY-2026-12-16 §1).
func (s *TargetService) GetByCredentialGrace(cred string) (*models.Target, bool, error) {
	if cred == "" {
		return nil, false, ErrEnrollTokenInvalid
	}
	return s.repo.GetByCredentialGrace(cred)
}

// CredentialFingerprint is the sha256 hex prefix (16 chars) a rotation frame
// carries and the runner's ack echoes back. The algorithm is part of the
// wire contract (both hub and runner compute it over the plaintext
// credential); changing it is a breaking protocol change.
func CredentialFingerprint(cred string) string {
	sum := sha256.Sum256([]byte(cred))
	return hex.EncodeToString(sum[:])[:16]
}

// RotateCredential mints a fresh per-target credential and swaps it into the
// targets row atomically (previous value parked in credential_prev). Returns
// the new credential and its fingerprint — the gateway sends both over the
// rotation frame and keeps the fingerprint to validate the runner's ack.
func (s *TargetService) RotateCredential(id uuid.UUID) (newCred, fingerprint string, err error) {
	cred, err := newRunnerCredential()
	if err != nil {
		return "", "", err
	}
	if _, err := s.repo.RotateCredential(id, cred); err != nil {
		return "", "", err
	}
	fp := CredentialFingerprint(cred)
	return cred, fp, nil
}

// ClearPrevCredential nulls the rotation grace column once the runner has
// acked the newest credential. A no-op when the column no longer holds the
// expected value (stale ack for an older rotation).
func (s *TargetService) ClearPrevCredential(id uuid.UUID, fingerprint string) error {
	// Pair the ack fingerprint against the LIVE credential: the runner echoes
	// the fingerprint of the value it just persisted, so the parked grace
	// entry clears only once that acked value is the current one. A stale ack
	// (older rotation) hashes to neither the live credential nor the grace
	// entry's role here and is a no-op — the grace window stays open until the
	// runner confirms the newest value.
	tg, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	if tg.CredentialPrev == nil || tg.RunnerCredential == nil {
		return nil
	}
	if CredentialFingerprint(*tg.RunnerCredential) != fingerprint {
		return nil // stale ack — leave the grace entry until the live value is confirmed
	}
	return s.repo.ClearCredentialPrev(id, *tg.CredentialPrev)
}

// newRunnerCredential mints a 256-bit per-target bearer credential.
func newRunnerCredential() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", common.ErrInternal.WithError(err)
	}
	return hex.EncodeToString(buf), nil
}
