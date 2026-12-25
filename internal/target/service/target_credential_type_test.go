package service

import (
	"strings"
	"testing"

	"github.com/google/uuid"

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
		{"unknown credential id", models.TargetAccessModeSSH, uuid.New(), "could not be read"},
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
