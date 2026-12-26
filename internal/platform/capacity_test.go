package platform

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// memStore is an in-memory SettingStore. NotFound is returned for keys
// that were never written, mirroring GormSettingStore's contract.
type memStore struct {
	values map[string]string
	failOn string // when set, Get/Put of this key fails with errBoom
}

var errBoom = errors.New("boom")

func newMemStore() *memStore { return &memStore{values: map[string]string{}} }

func (m *memStore) Get(key string) (string, error) {
	if key == m.failOn {
		return "", errBoom
	}
	v, ok := m.values[key]
	if !ok {
		return "", gorm.ErrRecordNotFound
	}
	return v, nil
}

func (m *memStore) Put(key, value string) error {
	if key == m.failOn {
		return errBoom
	}
	m.values[key] = value
	return nil
}

func TestExecCapacity_ValidateBounds(t *testing.T) {
	cases := []struct {
		n    int
		want bool
	}{
		{0, false}, {1, true}, {500, true}, {501, false}, {-1, false},
	}
	for _, c := range cases {
		err := ExecCapacity{MaxConcurrentJobs: c.n}.Validate()
		if (err == nil) != c.want {
			t.Errorf("Validate(%d) err=%v, want ok=%v", c.n, err, c.want)
		}
	}
}

func TestLoadExecCapacity_NotFoundIsUnset(t *testing.T) {
	c, found, err := LoadExecCapacity(newMemStore())
	if err != nil || found || c.MaxConcurrentJobs != 0 {
		t.Fatalf("unset must be found=false with no error: c=%+v found=%v err=%v", c, found, err)
	}
}

func TestLoadExecCapacity_RoundTrip(t *testing.T) {
	s := newMemStore()
	if err := SaveExecCapacity(s, ExecCapacity{MaxConcurrentJobs: 42}); err != nil {
		t.Fatalf("save: %v", err)
	}
	c, found, err := LoadExecCapacity(s)
	if err != nil || !found || c.MaxConcurrentJobs != 42 {
		t.Fatalf("round trip: c=%+v found=%v err=%v", c, found, err)
	}
}

// A damaged row must read as "unset" (fall back to env), not as an error
// and not as a bogus limit — the console stays usable and the executor
// keeps its deploy-time value.
func TestLoadExecCapacity_DamagedRowIsUnset(t *testing.T) {
	for _, raw := range []string{"{not json", `{"maxConcurrentJobs":"x"}`, `{"maxConcurrentJobs":0}`, `{"maxConcurrentJobs":9999}`} {
		s := newMemStore()
		s.values["exec_capacity"] = raw
		c, found, err := LoadExecCapacity(s)
		if err != nil || found {
			t.Errorf("raw %q must read as unset, got c=%+v found=%v err=%v", raw, c, found, err)
		}
	}
}

// Only "not found" means unset. Any other DB failure is surfaced so the
// executor can skip the round instead of silently running with the env
// default while the database is down.
func TestLoadExecCapacity_DbErrorIsNotUnset(t *testing.T) {
	s := newMemStore()
	s.failOn = "exec_capacity"
	_, found, err := LoadExecCapacity(s)
	if !errors.Is(err, errBoom) || found {
		t.Fatalf("db error must surface: found=%v err=%v", found, err)
	}
}

func TestSaveExecCapacity_RejectsOutOfRange(t *testing.T) {
	s := newMemStore()
	if err := SaveExecCapacity(s, ExecCapacity{MaxConcurrentJobs: 0}); err == nil {
		t.Fatal("0 must be rejected")
	}
	if _, ok := s.values["exec_capacity"]; ok {
		t.Fatal("a rejected value must not be stored")
	}
}

func TestExecCapacitySource_FallbackAndOverride(t *testing.T) {
	s := newMemStore()
	src := NewExecCapacitySource(s, 8)
	n, err := src.ExecCapacity()
	if err != nil || n != 8 {
		t.Fatalf("unset must fall back to 8, got n=%d err=%v", n, err)
	}
	if err := SaveExecCapacity(s, ExecCapacity{MaxConcurrentJobs: 3}); err != nil {
		t.Fatal(err)
	}
	if n, _ = src.ExecCapacity(); n != 3 {
		t.Fatalf("stored value must win, got %d", n)
	}
	s.failOn = "exec_capacity"
	if _, err := src.ExecCapacity(); !errors.Is(err, errBoom) {
		t.Fatalf("source must surface db errors, got %v", err)
	}
}

// ---- handler ----

func serveCapacity(t *testing.T, h *Handler, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	var req *http.Request
	if body == "" {
		req, _ = http.NewRequest(method, "/platform/settings/exec-capacity", nil)
	} else {
		req, _ = http.NewRequest(method, "/platform/settings/exec-capacity", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
	}
	c.Request = req
	if method == http.MethodGet {
		h.GetExecCapacity(c)
	} else {
		h.PutExecCapacity(c)
	}
	return w
}

func dataInt(t *testing.T, body []byte) (int, int) {
	t.Helper()
	var env struct {
		Code int `json:"code"`
		Data struct {
			MaxConcurrentJobs int `json:"maxConcurrentJobs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("bad envelope %s: %v", body, err)
	}
	return env.Code, env.Data.MaxConcurrentJobs
}

// GET on a hub that never saved a capacity reports the deploy-time value,
// so the console shows the limit actually in force rather than a blank.
func TestExecCapacityHandler_GetUnsetReportsFallback(t *testing.T) {
	h := NewHandler(newMemStore())
	h.SetExecCapacityFallback(8)
	code, n := dataInt(t, serveCapacity(t, h, http.MethodGet, "").Body.Bytes())
	if code != 0 || n != 8 {
		t.Fatalf("unset GET must report fallback 8, got code=%d n=%d", code, n)
	}
}

func TestExecCapacityHandler_PutThenGet(t *testing.T) {
	h := NewHandler(newMemStore())
	h.SetExecCapacityFallback(8)
	w := serveCapacity(t, h, http.MethodPut, `{"maxConcurrentJobs":12}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT must be 200, got %d: %s", w.Code, w.Body.String())
	}
	code, n := dataInt(t, serveCapacity(t, h, http.MethodGet, "").Body.Bytes())
	if code != 0 || n != 12 {
		t.Fatalf("GET after PUT must read 12, got code=%d n=%d", code, n)
	}
}

func TestExecCapacityHandler_PutRejectsOutOfRange(t *testing.T) {
	s := newMemStore()
	h := NewHandler(s)
	h.SetExecCapacityFallback(8)
	for _, body := range []string{`{"maxConcurrentJobs":0}`, `{"maxConcurrentJobs":501}`, `{"maxConcurrentJobs":"x"}`, `{`} {
		w := serveCapacity(t, h, http.MethodPut, body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("PUT %s must be 400, got %d", body, w.Code)
		}
	}
	if _, ok := s.values["exec_capacity"]; ok {
		t.Fatal("no rejected value may be stored")
	}
}
