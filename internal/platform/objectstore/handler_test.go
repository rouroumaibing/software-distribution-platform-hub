package objectstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	artifactstorage "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
)

func newHandlerForTest(t *testing.T) (*Handler, *memoryStore, *artifactstorage.Switchable) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := &memoryStore{values: map[string]string{}}
	sw := artifactstorage.NewSwitchable(nil)
	return NewHandler(store, sw, testCipher(t)), store, sw
}

func putRequest(body string) *http.Request {
	req, _ := http.NewRequest(http.MethodPut, "/platform/settings/object-storage", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func servePut(h *Handler, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = putRequest(body)
	h.Put(c)
	return w
}

// sentinelClient lets tests assert that a rejected Put never replaced the
// active driver.
type sentinelClient struct{}

func (sentinelClient) PresignDownload(_ string, _ time.Duration) (string, error) {
	return "", nil
}
func (sentinelClient) PresignUpload(_ string, _ time.Duration) (string, error) { return "", nil }
func (sentinelClient) Delete(_ context.Context, _ string) error                { return nil }

func TestPutWithUnreachableEndpointDoesNotPersistOrSwap(t *testing.T) {
	handler, st, sw := newHandlerForTest(t)
	initial := sentinelClient{}
	sw.Swap(&initial)

	body := `{"profile":"s3","driver":"s3","endpoint":"127.0.0.1:1","bucket":"sdp-artifacts","region":"us-east-1","secure":false,"autoCreateBucket":false,"accessKey":"ak","secretKey":"sk"}` // allow-hardcode: unreachable negative fixture
	w := servePut(handler, body)

	if w.Code == http.StatusOK {
		t.Fatalf("Put with unreachable endpoint returned 200; response=%s", w.Body.String())
	}
	if _, found, _ := Load(st); found {
		t.Fatal("unreachable profile was persisted before connectivity check")
	}
	if sw.Current() != &initial {
		t.Fatal("unreachable profile was swapped in before connectivity check")
	}
}

// fakeS3 serves just enough S3 protocol for the HEAD-bucket probe. BucketExists
// uses HEAD /<bucket>; MakeBucket uses PUT /<bucket>. Both succeed here so auto
// create can be exercised too.
func fakeS3(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead && r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
}

func TestPutReachableEndpointPersistsAndSwaps(t *testing.T) {
	srv := fakeS3(t)
	defer srv.Close()
	handler, st, sw := newHandlerForTest(t)
	initial := sentinelClient{}
	sw.Swap(&initial)

	endpoint := strings.TrimPrefix(srv.URL, "http://")
	body := fmt.Sprintf(`{"profile":"s3","driver":"s3","endpoint":%q,"bucket":"sdp-artifacts","region":"us-east-1","secure":false,"autoCreateBucket":true,"accessKey":"ak","secretKey":"sk"}`, endpoint)
	w := servePut(handler, body)

	if w.Code != http.StatusOK {
		t.Fatalf("Put with reachable endpoint status=%d, want 200; response=%s", w.Code, w.Body.String())
	}
	s, found, err := Load(st)
	if err != nil || !found {
		t.Fatalf("reachable profile was not persisted: found=%v err=%v", found, err)
	}
	if s.Endpoint != endpoint || !s.AutoCreateBucket {
		t.Fatalf("persisted profile mismatch: %+v", s)
	}
	if sw.Current() == &initial {
		t.Fatal("reachable profile was not swapped in")
	}
	if _, ok := sw.Current().(*artifactstorage.S3); !ok {
		t.Fatalf("swapped client is %T, want *storage.S3", sw.Current())
	}
}

func TestValidateIsAppliedBeforeAnyConnection(t *testing.T) {
	handler, st, sw := newHandlerForTest(t)
	initial := sentinelClient{}
	sw.Swap(&initial)

	body := `{"profile":"s3","driver":"s3","endpoint":"127.0.0.1:1","bucket":"INVALID","accessKey":"ak","secretKey":"sk"}` // allow-hardcode: invalid-input fixture
	w := servePut(handler, body)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid profile status=%d, want 400; response=%s", w.Code, w.Body.String())
	}
	if _, found, _ := Load(st); found {
		t.Fatal("invalid profile was persisted")
	}
	if sw.Current() != &initial {
		t.Fatal("invalid profile was swapped in")
	}
}

func TestReadAPIWorksWithoutCipher(t *testing.T) {
	st := &memoryStore{values: map[string]string{}}
	h := NewHandler(st, artifactstorage.NewSwitchable(nil), nil)
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodGet, "/platform/settings/object-storage", nil)
	h.Get(c)
	if w.Code != http.StatusOK {
		t.Fatalf("GET without cipher status=%d, want 200; response=%s", w.Code, w.Body.String())
	}
}

func TestNewCipherMissingKeyRejectsWrite(t *testing.T) {
	if _, err := NewCipher(""); !errors.Is(err, ErrNoCipher) {
		t.Fatalf("expected ErrNoCipher, got %v", err)
	}
}
