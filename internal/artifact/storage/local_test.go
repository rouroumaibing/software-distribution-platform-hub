package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func newTestLocal(t *testing.T) *Local {
	t.Helper()
	gin.SetMode(gin.TestMode)
	l, err := NewLocal(filepath.Join(t.TempDir(), "artifacts"), "test-secret", "http://hub.test")
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	return l
}

func serve(l *Local, method, requestURI string, body io.Reader) *httptest.ResponseRecorder {
	r := gin.New()
	r.Any(RoutePrefixPattern(), l.GinHandler())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, requestURI, body)
	r.ServeHTTP(w, req)
	return w
}

func setQuery(u *url.URL, k, v string) {
	q := u.Query()
	q.Set(k, v)
	u.RawQuery = q.Encode()
}

func TestLocalPresignRoundTrip(t *testing.T) {
	l := newTestLocal(t)

	upURL, err := l.PresignUpload("components/abc/v1.0.0/app.tar.gz", time.Minute)
	if err != nil {
		t.Fatalf("PresignUpload: %v", err)
	}
	if !strings.HasPrefix(upURL, "http://hub.test"+storageRoute) {
		t.Fatalf("upload URL has unexpected base: %s", upURL)
	}

	// Upload through the signed URL (path-escape round trip).
	u, _ := url.Parse(upURL)
	if w := serve(l, http.MethodPut, u.RequestURI(), bytes.NewReader([]byte("hello artifact"))); w.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body=%s", w.Code, w.Body.String())
	}

	// Download through the signed URL and compare bytes.
	dlURL, err := l.PresignDownload("components/abc/v1.0.0/app.tar.gz", time.Minute)
	if err != nil {
		t.Fatalf("PresignDownload: %v", err)
	}
	u, _ = url.Parse(dlURL)
	w := serve(l, http.MethodGet, u.RequestURI(), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("download status = %d, body=%s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != "hello artifact" {
		t.Fatalf("downloaded %q", got)
	}

	// Delete removes the object.
	if err := l.Delete(context.Background(), "components/abc/v1.0.0/app.tar.gz"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

func TestLocalVerifyRejects(t *testing.T) {
	l := newTestLocal(t)

	// Traversal keys must be rejected at mint time.
	if _, err := l.PresignUpload("../escape", time.Minute); err == nil {
		t.Fatalf("PresignUpload accepted traversal key")
	}

	// Wrong method: a PUT signature must not authorize a GET.
	putURL, err := l.PresignUpload("k.txt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(putURL)
	if w := serve(l, http.MethodGet, u.RequestURI(), nil); w.Code == http.StatusOK {
		t.Fatalf("GET with PUT signature accepted")
	}

	// Tampered signature.
	dlURL, err := l.PresignDownload("k.txt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(dlURL)
	setQuery(u, "sig", "deadbeef")
	if w := serve(l, http.MethodGet, u.RequestURI(), nil); w.Code != http.StatusForbidden {
		t.Fatalf("tampered signature: status = %d", w.Code)
	}

	// Expired signature.
	u, _ = url.Parse(dlURL)
	setQuery(u, "exp", "1")
	if w := serve(l, http.MethodGet, u.RequestURI(), nil); w.Code != http.StatusForbidden {
		t.Fatalf("expired signature: status = %d", w.Code)
	}
}

func TestValidateKey(t *testing.T) {
	valid := []string{"a", "a/b/c.tar.gz", "components/abc v1/app~1.bin"}
	for _, k := range valid {
		if err := ValidateKey(k); err != nil {
			t.Errorf("ValidateKey(%q) = %v, want nil", k, err)
		}
	}
	invalid := []string{"", "/abs", "../up", "a/../b", "a//b", "./a", ".hidden", "a/.tmp/x", strings.Repeat("x", 513)}
	for _, k := range invalid {
		if err := ValidateKey(k); err == nil {
			t.Errorf("ValidateKey(%q) = nil, want error", k)
		}
	}
}

func TestUploadHasNoLeftoverTemp(t *testing.T) {
	l := newTestLocal(t)
	key := "components/111/2.0.0/server"
	up, err := l.PresignUpload(key, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(up)
	if w := serve(l, http.MethodPut, u.RequestURI(), strings.NewReader("payload")); w.Code != 200 {
		t.Fatalf("upload: %d", w.Code)
	}
	err = filepath.Walk(l.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(p, ".part") {
			t.Errorf("leftover temp file: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// --- Store byte-plane (the default filesystem backend) ---

func TestLocalPutOpenRoundTrip(t *testing.T) {
	l := newTestLocal(t)
	ctx := context.Background()
	body := []byte("artifact-bytes-0123456789")

	info, err := l.Put(ctx, "artifacts/ab/cd/abcd1234", bytes.NewReader(body), 1024)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if info.Size != int64(len(body)) {
		t.Fatalf("size = %d, want %d", info.Size, len(body))
	}
	sum := sha256.Sum256(body)
	if info.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256 mismatch: %s", info.SHA256)
	}

	rc, got, err := l.Open(ctx, "artifacts/ab/cd/abcd1234")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, body) {
		t.Fatalf("round trip mismatch: %q", data)
	}
	if got.Size != info.Size {
		t.Fatalf("Open size = %d, want %d", got.Size, info.Size)
	}
}

func TestLocalPutOversize(t *testing.T) {
	l := newTestLocal(t)
	_, err := l.Put(context.Background(), "big.bin", strings.NewReader("0123456789"), 5)
	if err != ErrTooLarge {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	// The failed upload must not leave the object behind.
	if _, _, err := l.Open(context.Background(), "big.bin"); err != ErrNotFound {
		t.Fatalf("Open after oversize = %v, want ErrNotFound", err)
	}
}

func TestLocalPutOverwritesAtomically(t *testing.T) {
	l := newTestLocal(t)
	ctx := context.Background()
	if _, err := l.Put(ctx, "k.bin", strings.NewReader("v1"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Put(ctx, "k.bin", strings.NewReader("v2-longer"), 0); err != nil {
		t.Fatal(err)
	}
	rc, _, err := l.Open(ctx, "k.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	data, _ := io.ReadAll(rc)
	if string(data) != "v2-longer" {
		t.Fatalf("content = %q, want v2-longer", data)
	}
	// No staging residue: .tmp must be empty after successful puts.
	entries, _ := os.ReadDir(filepath.Join(l.root, ".tmp"))
	if len(entries) != 0 {
		t.Fatalf(".tmp not empty: %d entries", len(entries))
	}
}

func TestLocalRejectsReservedNames(t *testing.T) {
	l := newTestLocal(t)
	ctx := context.Background()
	for _, key := range []string{".store-id", ".tmp/evil", "a/.tmp/evil"} {
		if _, err := l.Put(ctx, key, strings.NewReader("x"), 0); err == nil {
			t.Errorf("Put(%q) accepted, want rejection", key)
		}
	}
}

func TestLocalStoreIDStableAcrossRestarts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "artifacts")
	l1, err := NewLocal(root, "s", "http://hub.test")
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	l2, err := NewLocal(root, "s", "http://hub.test")
	if err != nil {
		t.Fatalf("NewLocal restart: %v", err)
	}
	if l1.StoreID() == "" || l1.StoreID() != l2.StoreID() {
		t.Fatalf("store id not stable: %q vs %q", l1.StoreID(), l2.StoreID())
	}
}

func TestLocalCheckWritable(t *testing.T) {
	l := newTestLocal(t)
	if err := l.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	// A read-only root must fail the probe.
	l2, err := NewLocal(filepath.Join(t.TempDir(), "ro"), "s", "http://hub.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l2.root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(l2.root, 0o755) })
	if err := l2.Check(context.Background()); err == nil {
		t.Fatalf("Check on read-only root = nil, want error")
	}
}

func TestLocalCleanTmp(t *testing.T) {
	l := newTestLocal(t)
	tmpDir := filepath.Join(l.root, ".tmp")
	old := filepath.Join(tmpDir, "stale-upload")
	if err := os.WriteFile(old, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(tmpDir, "fresh-upload")
	if err := os.WriteFile(fresh, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	n, err := l.CleanTmp(time.Hour)
	if err != nil {
		t.Fatalf("CleanTmp: %v", err)
	}
	if n != 1 {
		t.Fatalf("removed = %d, want 1", n)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("stale file survived")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh file removed: %v", err)
	}
}

// TestLocalStoreIDConcurrentFirstStart: multi-replica first boot on a shared
// RWX volume — every replica sees "no .store-id" at the same instant. The
// O_EXCL create must let exactly one winner through and make every loser
// converge on the winner's UUID (§7 多副本首启竞态).
func TestLocalStoreIDConcurrentFirstStart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "artifacts")
	const replicas = 8

	ids := make([]string, replicas)
	errs := make([]error, replicas)
	var wg sync.WaitGroup
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l, err := NewLocal(root, "secret", "http://hub.test")
			if err != nil {
				errs[i] = err
				return
			}
			ids[i] = l.StoreID()
		}(i)
	}
	wg.Wait()

	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("replica %d: NewLocal: %v", i, errs[i])
		}
	}
	for i := 1; i < replicas; i++ {
		if ids[i] != ids[0] {
			t.Fatalf("replica %d store id %q diverged from %q", i, ids[i], ids[0])
		}
	}
	data, err := os.ReadFile(filepath.Join(root, ".store-id"))
	if err != nil {
		t.Fatalf("marker unreadable: %v", err)
	}
	if strings.TrimSpace(string(data)) != ids[0] {
		t.Fatalf("marker %q != converged id %q", string(data), ids[0])
	}
}

// TestLocalStoreIDRecoversEmptyMarker: a zero-length marker is crash residue,
// not an identity — the next start must replace it instead of failing forever
// (O_EXCL would never succeed over an existing file).
func TestLocalStoreIDRecoversEmptyMarker(t *testing.T) {
	oldWait := storeIDContentWait
	storeIDContentWait = 50 * time.Millisecond
	t.Cleanup(func() { storeIDContentWait = oldWait })

	root := filepath.Join(t.TempDir(), "artifacts")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".store-id"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := NewLocal(root, "secret", "http://hub.test")
	if err != nil {
		t.Fatalf("NewLocal over empty marker: %v", err)
	}
	if l.StoreID() == "" {
		t.Fatal("store id empty after recovery")
	}
}
