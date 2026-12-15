package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// signingFakeStore counts presign calls; every call succeeds (authz is the
// subject under test, not the storage driver).
type signingFakeStore struct{ uploads, downloads int }

func (f *signingFakeStore) PresignDownload(key string, expiry time.Duration) (string, error) {
	f.downloads++
	return "https://signed/get/" + key, nil
}
func (f *signingFakeStore) PresignUpload(key string, expiry time.Duration) (string, error) {
	f.uploads++
	return "https://signed/put/" + key, nil
}
func (f *signingFakeStore) Delete(context.Context, string) error { return nil }

type fakeRunScope struct {
	declared map[uuid.UUID][]string
	err      error
}

func (f fakeRunScope) DeclaredKeys(_ context.Context, runID uuid.UUID) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.declared[runID], nil
}

func TestAuthorizeKey_RunScoped(t *testing.T) {
	runID := uuid.New()
	scope := fakeRunScope{declared: map[uuid.UUID][]string{
		runID: {"components/abc/v1/out.tar.gz"},
	}}
	svc := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute, runScope: scope}

	// Declared key → allowed.
	if _, err := svc.UploadURL(context.Background(), "components/abc/v1/out.tar.gz", &runID); err != nil {
		t.Fatalf("declared upload: err=%v, want nil", err)
	}
	// Undeclared key → 403.
	_, err := svc.UploadURL(context.Background(), "components/OTHER/v9/secret.tar.gz", &runID)
	if !isForbidden(err) {
		t.Fatalf("undeclared key err = %v, want 403", err)
	}
	// Consume side: same matrix.
	if _, err := svc.KeyDownloadURLScoped(context.Background(), "components/abc/v1/out.tar.gz", &runID); err != nil {
		t.Fatalf("declared download: err=%v, want nil", err)
	}
	_, err = svc.KeyDownloadURLScoped(context.Background(), "nope", &runID)
	if !isForbidden(err) {
		t.Fatalf("undeclared download err = %v, want 403", err)
	}
}

func TestAuthorizeKey_PlaceholderPattern(t *testing.T) {
	runID := uuid.New()
	scope := fakeRunScope{declared: map[uuid.UUID][]string{
		runID: {"components/abc/${VERSION}/payload-${NAME}.txt"},
	}}
	svc := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute, runScope: scope}
	if _, err := svc.UploadURL(context.Background(), "components/abc/v0.6.3/payload-g6.txt", &runID); err != nil {
		t.Fatalf("placeholder match: err=%v, want nil", err)
	}
	// Placeholder must not span slashes.
	if _, err := svc.UploadURL(context.Background(), "components/abc/a/b/payload-x.txt", &runID); !isForbidden(err) {
		t.Fatalf("placeholder spanning slash err = %v, want 403", err)
	}
}

// TestAuthorizeKey_NoRunIdentityFails pins #29-D: the global bridge is
// gone, so signing without a run identity is 403 with a self-describing
// errorCode and migration guidance — even when the key matches a declared
// pattern. Both endpoints must fail closed.
func TestAuthorizeKey_NoRunIdentityFails(t *testing.T) {
	svc := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute,
		runScope: fakeRunScope{declared: map[uuid.UUID][]string{}}}
	for _, op := range []struct {
		name string
		call func() error
	}{
		{"upload", func() error {
			_, err := svc.UploadURL(context.Background(), "components/abc/v2/out.tar.gz", nil)
			return err
		}},
		{"download", func() error {
			_, err := svc.KeyDownloadURLScoped(context.Background(), "components/abc/v2/out.tar.gz", nil)
			return err
		}},
	} {
		err := op.call()
		if !isForbidden(err) {
			t.Fatalf("%s without run identity: err=%v, want 403", op.name, err)
		}
		ae := err.(*common.APIError)
		if ae.ErrorCode != "ERR.11403006" {
			t.Errorf("%s errorCode = %q, want ERR.11403006", op.name, ae.ErrorCode)
		}
		if len(ae.Reasons) == 0 {
			t.Errorf("%s 403 must carry migration guidance in reasons", op.name)
		}
	}
	// Unwired runScope is equally fail-closed.
	unwired := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute}
	if _, err := unwired.UploadURL(context.Background(), "anything", nil); !isForbidden(err) {
		t.Fatalf("unwired scope err = %v, want 403 (fail-closed)", err)
	}
}

func TestAuthorizeKey_RunScopeErrorFails(t *testing.T) {
	runID := uuid.New()
	scope := fakeRunScope{err: errors.New("terminal run")}
	svc := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute, runScope: scope}
	if _, err := svc.UploadURL(context.Background(), "components/abc/v1/out.tar.gz", &runID); !isForbidden(err) {
		t.Fatalf("scope error err = %v, want 403", err)
	}
}

func TestMatchDeclaredKey_Edge(t *testing.T) {
	if matchDeclaredKey("k", nil) {
		t.Fatal("empty declared set must not match anything")
	}
	if !matchDeclaredKey("a/b", []string{"a/b"}) {
		t.Fatal("exact match failed")
	}
}

// isForbidden reports whether err is a 403-shaped APIError.
func isForbidden(err error) bool {
	ae, ok := err.(*common.APIError)
	return ok && ae.Code == http.StatusForbidden
}
