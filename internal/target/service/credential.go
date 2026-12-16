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

// ErrEnrollTokenInvalid reports an enroll token or credential that cannot
// authenticate (unknown / expired / revoked / empty). The gateway answers
// every failure with a uniform 401.
var ErrEnrollTokenInvalid = errors.New("enroll token invalid or already used")

// ConsumeEnrollToken trades the group-level enroll token (issued by
// GenerateEnrollToken, carried in the join bundle) plus the runner-supplied
// cluster-id for a per-instance gateway credential — the hub-side half of WS
// state ② (RUNNER-IDENTITY-1N-2026-12-16 §3). The token is consumable
// repeatedly within its TTL window (one consumption = one enrolled replica);
// each consumption upserts the (target, cluster-id) instance row with a fresh
// per-instance credential. expectName, when non-empty, asserts the token is
// being presented under its own target's name.
func (s *TargetService) ConsumeEnrollToken(token, expectName, clusterID string) (*models.Target, *models.RunnerInstance, string, error) {
	if token == "" {
		return nil, nil, "", ErrEnrollTokenInvalid
	}
	if clusterID == "" || len(clusterID) > 64 {
		// The cluster-id is the instance identity (GitLab system_id analogue):
		// it must be present and bounded — the runner derives it at startup.
		return nil, nil, "", ErrEnrollTokenInvalid
	}
	cred, err := newRunnerCredential()
	if err != nil {
		return nil, nil, "", err
	}
	tg, inst, err := s.instances.ConsumeEnrollToken(token, expectName, clusterID, cred)
	if err != nil {
		return nil, nil, "", ErrEnrollTokenInvalid
	}
	return tg, inst, cred, nil
}

// GetInstanceByCredentialGrace resolves a credential against both live
// columns of runner_instances (credential, then the rotation grace column
// credential_prev). grace=true means the runner authenticated with its
// previous credential — one rotation behind — and the caller must re-push the
// newest credential right after the handshake (RUNNER-ENROLL-ONLY-2026-12-16
// §1 semantics, now per instance).
func (s *TargetService) GetInstanceByCredentialGrace(cred string) (*models.RunnerInstance, *models.Target, bool, error) {
	if cred == "" {
		return nil, nil, false, ErrEnrollTokenInvalid
	}
	return s.instances.GetInstanceByCredentialGrace(cred)
}

// CredentialFingerprint is the sha256 hex prefix (16 chars) a rotation frame
// carries and the runner's ack echoes back. The algorithm is part of the
// wire contract (both hub and runner compute it over the plaintext
// credential); changing it is a breaking protocol change.
func CredentialFingerprint(cred string) string {
	sum := sha256.Sum256([]byte(cred))
	return hex.EncodeToString(sum[:])[:16]
}

// RotateInstanceCredential mints a fresh per-instance credential and swaps it
// into the runner_instances row atomically (previous value parked in
// credential_prev). Returns the new credential and its fingerprint — the
// gateway sends both over the rotation frame and keeps the fingerprint to
// validate the runner's ack.
func (s *TargetService) RotateInstanceCredential(id uuid.UUID) (newCred, fingerprint string, err error) {
	cred, err := newRunnerCredential()
	if err != nil {
		return "", "", err
	}
	if _, err := s.instances.RotateInstanceCredential(id, cred); err != nil {
		return "", "", err
	}
	fp := CredentialFingerprint(cred)
	return cred, fp, nil
}

// ClearPrevInstanceCredential nulls the rotation grace column once the runner
// has acked the newest credential. A no-op when the column no longer holds
// the expected value (stale ack for an older rotation).
func (s *TargetService) ClearPrevInstanceCredential(id uuid.UUID, fingerprint string) error {
	// Pair the ack fingerprint against the LIVE credential: the runner echoes
	// the fingerprint of the value it just persisted, so the parked grace
	// entry clears only once that acked value is the current one. A stale ack
	// (older rotation) is a no-op — the grace window stays open until the
	// runner confirms the newest value.
	inst, err := s.instances.GetInstanceByID(id)
	if err != nil {
		return err
	}
	if inst.CredentialPrev == nil || inst.Credential == nil {
		return nil
	}
	if CredentialFingerprint(*inst.Credential) != fingerprint {
		return nil // stale ack — leave the grace entry until the live value is confirmed
	}
	return s.instances.ClearInstanceCredentialPrev(id, *inst.CredentialPrev)
}

// newRunnerCredential mints a 256-bit per-instance bearer credential.
func newRunnerCredential() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", common.ErrInternal.WithError(err)
	}
	return hex.EncodeToString(buf), nil
}

// RevokeEnrollToken invalidates the group-level enroll token ahead of its
// TTL (console explicit revoke, RUNNER-IDENTITY-1N-2026-12-16 §3). Enrolled
// instances keep their credentials — revocation only closes enrollment.
func (s *TargetService) RevokeEnrollToken(id uuid.UUID) error {
	tg, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	tg.EnrollToken = nil
	tg.EnrollTokenExpireAt = nil
	return s.repo.Update(tg)
}

// TouchInstanceHeartbeat records per-instance liveness (gateway dial /
// heartbeat frames). Best effort — the target-level heartbeat remains the
// console's online/offline source of truth.
func (s *TargetService) TouchInstanceHeartbeat(id uuid.UUID) error {
	return s.instances.TouchInstanceHeartbeat(id)
}

// ListInstancesByTarget enumerates the runner instances enrolled under the
// target (console target detail, 1:N observability).
func (s *TargetService) ListInstancesByTarget(targetID uuid.UUID) ([]models.RunnerInstance, error) {
	return s.instances.ListByTarget(targetID)
}
