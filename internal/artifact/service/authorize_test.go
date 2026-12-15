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

type fakeGlobalScope struct{ patterns []string }

func (f fakeGlobalScope) DeclaredKeyPatterns(context.Context) ([]string, error) {
	return f.patterns, nil
}

func TestAuthorizeKey_RunScoped(t *testing.T) {
	runID := uuid.New()
	scope := fakeRunScope{declared: map[uuid.UUID][]string{
		runID: {"components/abc/v1/out.tar.gz"},
	}}
	svc := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute, runScope: scope}

	// Declared key → allowed, never flagged legacy.
	if _, legacy, err := svc.UploadURL(context.Background(), "components/abc/v1/out.tar.gz", &runID); err != nil || legacy {
		t.Fatalf("declared upload: err=%v legacy=%v, want nil/false", err, legacy)
	}
	// Undeclared key → 403.
	_, _, err := svc.UploadURL(context.Background(), "components/OTHER/v9/secret.tar.gz", &runID)
	if !isForbidden(err) {
		t.Fatalf("undeclared key err = %v, want 403", err)
	}
	// Consume side: same matrix.
	if _, legacy, err := svc.KeyDownloadURLScoped(context.Background(), "components/abc/v1/out.tar.gz", &runID); err != nil || legacy {
		t.Fatalf("declared download: err=%v legacy=%v, want nil/false", err, legacy)
	}
	_, _, err = svc.KeyDownloadURLScoped(context.Background(), "nope", &runID)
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
	if _, legacy, err := svc.UploadURL(context.Background(), "components/abc/v0.6.3/payload-g6.txt", &runID); err != nil || legacy {
		t.Fatalf("placeholder match: err=%v legacy=%v, want nil/false", err, legacy)
	}
	// Placeholder must not span slashes.
	if _, _, err := svc.UploadURL(context.Background(), "components/abc/a/b/payload-x.txt", &runID); !isForbidden(err) {
		t.Fatalf("placeholder spanning slash err = %v, want 403", err)
	}
}

func TestAuthorizeKey_GlobalBridge(t *testing.T) {
	svc := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute,
		globalScope: fakeGlobalScope{patterns: []string{"components/abc/${VERSION}/out.tar.gz"}}}
	// Bridge match → success with legacy=true (the #29-W deprecation signal).
	if _, legacy, err := svc.UploadURL(context.Background(), "components/abc/v2/out.tar.gz", nil); err != nil || !legacy {
		t.Fatalf("global bridge match: err=%v legacy=%v, want nil/true", err, legacy)
	}
	if _, legacy, err := svc.KeyDownloadURLScoped(context.Background(), "components/abc/v2/out.tar.gz", nil); err != nil || !legacy {
		t.Fatalf("global bridge download: err=%v legacy=%v, want nil/true", err, legacy)
	}
	_, _, err := svc.UploadURL(context.Background(), "components/zzz/v1/out.tar.gz", nil)
	if !isForbidden(err) {
		t.Fatalf("global bridge miss err = %v, want 403", err)
	}
}

func TestAuthorizeKey_FailClosed_NoScopes(t *testing.T) {
	svc := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute}
	_, _, err := svc.UploadURL(context.Background(), "anything", nil)
	if !isForbidden(err) {
		t.Fatalf("unwired scopes err = %v, want 403 (fail-closed)", err)
	}
}

func TestAuthorizeKey_RunScopeErrorFails(t *testing.T) {
	runID := uuid.New()
	scope := fakeRunScope{err: errors.New("terminal run")}
	svc := &ArtifactService{store: &signingFakeStore{}, urlExpiry: time.Minute, runScope: scope}
	if _, _, err := svc.UploadURL(context.Background(), "components/abc/v1/out.tar.gz", &runID); !isForbidden(err) {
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
