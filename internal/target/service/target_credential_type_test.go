package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	credmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// credTypeOf stub: the map is the credential table; entries absent → not found.
func stubLookup(table map[uuid.UUID]string) CredentialTypeLookup {
	return func(id uuid.UUID) (string, error) {
		t, ok := table[id]
		if !ok {
			return "", errNotFound
		}
		return t, nil
	}
}

var errNotFound = &notFoundError{}

type notFoundError struct{}

func (*notFoundError) Error() string { return "record not found" }

// Is mirrors gorm.ErrRecordNotFound the way the real repository does: the
// production lookup wraps gorm's sentinel, so the fake must too or the
// not-found branch under test never fires (same fake-fidelity lesson as hub#72).
func (*notFoundError) Is(target error) bool { return target == gorm.ErrRecordNotFound }

// errLookupBroken stands in for a non-not-found storage failure (connection
// dropped, decryption backend unavailable) that must surface as a 500, not a 400.
var errLookupBroken = errors.New("storage unavailable")

// validateCredentialType is the hub-side half of console#29: a target whose
// credentialRef points at a type that cannot back its access mode must be
// rejected at write time, not accepted and then fail on first use.
func TestValidateCredentialType(t *testing.T) {
	kubeID, sshKeyID, sshPwdID, basicID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	table := map[uuid.UUID]string{
		kubeID:   credmodels.CredTypeKubeconfig,
		sshKeyID: credmodels.CredTypeSSHKey,
		sshPwdID: credmodels.CredTypeSSHPassword,
		basicID:  credmodels.CredTypeBasic,
	}
	svc := &TargetService{credTypeOf: stubLookup(table)}

	cases := []struct {
		name    string
		mode    string
		ref     uuid.UUID
		wantErr string // substring; empty = must pass
	}{
		{"kubeconfig cred on kubeconfig target", models.TargetAccessModeKubeconfig, kubeID, ""},
		{"ssh-key cred on ssh target", models.TargetAccessModeSSH, sshKeyID, ""},
		{"ssh-password cred on ssh target", models.TargetAccessModeSSH, sshPwdID, ""},
		{"kubeconfig cred on ssh target", models.TargetAccessModeSSH, kubeID, `cannot use a "kubeconfig" credential`},
		{"ssh-key cred on kubeconfig target", models.TargetAccessModeKubeconfig, sshKeyID, `cannot use a "ssh-key" credential`},
		{"basic cred on kubeconfig target", models.TargetAccessModeKubeconfig, basicID, `cannot use a "basic" credential`},
		{"unknown credential id", models.TargetAccessModeSSH, uuid.New(), "no longer exists"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := tc.ref.String()
			tg := &models.Target{AccessMode: tc.mode, CredentialRef: &ref}
			err := svc.validateCredentialType(tg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want pass, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Unwired lookup (unit-test shape) and non-UUID refs skip the check: the
// former because there is nothing to ask, the latter because the credential
// store rejects it on use and validateAccessMode already required non-empty.
func TestValidateCredentialType_Skips(t *testing.T) {
	ref := "not-a-uuid"
	if err := (&TargetService{}).validateCredentialType(&models.Target{AccessMode: models.TargetAccessModeSSH, CredentialRef: &ref}); err != nil {
		t.Fatalf("unwired lookup must skip, got %v", err)
	}
	svc := &TargetService{credTypeOf: stubLookup(map[uuid.UUID]string{})}
	if err := svc.validateCredentialType(&models.Target{AccessMode: models.TargetAccessModeSSH, CredentialRef: &ref}); err != nil {
		t.Fatalf("non-UUID ref must skip, got %v", err)
	}
	if err := svc.validateCredentialType(&models.Target{AccessMode: models.TargetAccessModeSSH}); err != nil {
		t.Fatalf("nil ref must skip, got %v", err)
	}
}

// Lookup failures split by kind: not-found is the caller's problem (400, with
// a message naming the fix), anything else is ours (500, no misleading hint).
func TestValidateCredentialType_LookupFailureKinds(t *testing.T) {
	ref := uuid.New().String()
	tg := &models.Target{AccessMode: models.TargetAccessModeSSH, CredentialRef: &ref}

	notFound := &TargetService{credTypeOf: func(uuid.UUID) (string, error) { return "", gorm.ErrRecordNotFound }}
	err := notFound.validateCredentialType(tg)
	if err == nil || !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("not-found: want 400 naming the fix, got %v", err)
	}
	assertAPIStatus(t, err, common.ErrBadRequest, "not-found")

	broken := &TargetService{credTypeOf: func(uuid.UUID) (string, error) { return "", errLookupBroken }}
	err = broken.validateCredentialType(tg)
	if err == nil || !strings.Contains(err.Error(), "storage unavailable") {
		t.Fatalf("storage failure: want wrapped cause, got %v", err)
	}
	assertAPIStatus(t, err, common.ErrInternal, "storage failure")
}

// assertAPIStatus checks that err carries the same Status and ErrorCode family
// as the reference singleton. APIError has no Is/Unwrap, so errors.Is against
// the singleton never matches; Status + ErrorCode is what the middleware
// actually renders.
func assertAPIStatus(t *testing.T, err error, want *common.APIError, label string) {
	t.Helper()
	var apiErr *common.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("%s: want *common.APIError, got %T (%v)", label, err, err)
	}
	if apiErr.Status != want.Status || apiErr.ErrorCode != want.ErrorCode {
		t.Fatalf("%s: want %s/%s, got %s/%s (%v)", label, want.Status, want.ErrorCode, apiErr.Status, apiErr.ErrorCode, err)
	}
}
