package common

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// echoRow is a minimal model with a bare ID column: it proves EchoCreated
// works for models that do not embed Base, as long as they declare GetID.
type echoRow struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

func (r echoRow) GetID() uuid.UUID { return r.ID }

// echoGetter is a Getter whose Get can be scripted to succeed or fail.
type echoGetter struct {
	row   echoRow
	fails bool
}

func (g echoGetter) Get(uuid.UUID) (*echoRow, error) {
	if g.fails {
		return nil, errors.New("re-read boom")
	}
	r := g.row
	return &r, nil
}

func runEcho(t *testing.T, fn func(c *gin.Context)) (*httptest.ResponseRecorder, *gin.Context) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	fn(c)
	return w, c
}

func decodeData(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return env.Data
}

func TestEchoCreated_RereadsPersistedRow(t *testing.T) {
	id := uuid.New()
	// The bound body still carries a zero ID; only the re-read knows it.
	in := &echoRow{Name: "as-sent"}
	stored := echoRow{ID: id, Name: "as-stored"}

	w, c := runEcho(t, func(c *gin.Context) {
		EchoCreated(c, echoGetter{row: stored}, in)
	})

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", w.Code)
	}
	data := decodeData(t, w.Body.Bytes())
	if data["name"] != "as-stored" {
		t.Errorf("echoed body = as-sent, want persisted row (name=%v)", data["name"])
	}
	if data["id"] != id.String() {
		t.Errorf("id = %v, want %s (persisted ID, not the zero ID from the body)", data["id"], id)
	}
	if len(c.Errors) != 0 {
		t.Errorf("no error expected on successful re-read, got %v", c.Errors)
	}
}

func TestEchoCreated_RereadFailureEchoesBodyNotError(t *testing.T) {
	// The row is committed when Get fails. Failing the request here would
	// make the client retry and create a duplicate, so the body is echoed.
	in := &echoRow{Name: "as-sent"}

	w, c := runEcho(t, func(c *gin.Context) {
		EchoCreated(c, echoGetter{fails: true}, in)
	})

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (row is committed; must not become 5xx)", w.Code)
	}
	data := decodeData(t, w.Body.Bytes())
	if data["name"] != "as-sent" {
		t.Errorf("fallback body name = %v, want as-sent", data["name"])
	}
	if len(c.Errors) != 1 {
		t.Fatalf("re-read error must be attached to c.Errors for logging, got %d", len(c.Errors))
	}
}

func TestEchoCreated_ZeroIDFallsBackToBody(t *testing.T) {
	// EchoCreated derives the re-read key from the bound row, not from a
	// separate argument (EchoUpdated takes an explicit id). A row whose ID
	// was never back-filled — a repository that bypasses GORM's RETURNING,
	// or a model without a DB default — therefore re-reads uuid.Nil. This
	// test pins the failure mode: the lookup misses, the body is echoed,
	// and the re-read error is surfaced rather than a 5xx.
	in := &echoRow{Name: "as-sent"}

	w, c := runEcho(t, func(c *gin.Context) {
		EchoCreated(c, echoGetter{fails: true}, in)
	})

	if in.ID != uuid.Nil {
		t.Fatalf("precondition: in.ID must be uuid.Nil for this test to mean anything")
	}
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (fallback, not 5xx)", w.Code)
	}
	if data := decodeData(t, w.Body.Bytes()); data["id"] != uuid.Nil.String() {
		t.Errorf("fallback echoed id = %v, want the zero uuid (nothing better is known)", data["id"])
	}
	if len(c.Errors) != 1 {
		t.Fatalf("re-read error must be attached to c.Errors, got %d", len(c.Errors))
	}
}

func TestEchoUpdated_RereadsPersistedRow(t *testing.T) {
	id := uuid.New()
	in := &echoRow{Name: "as-sent"}
	stored := echoRow{ID: id, Name: "as-stored"}

	w, _ := runEcho(t, func(c *gin.Context) {
		EchoUpdated(c, echoGetter{row: stored}, id, in)
	})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if data := decodeData(t, w.Body.Bytes()); data["name"] != "as-stored" {
		t.Errorf("echoed body = as-sent, want persisted row (name=%v)", data["name"])
	}
}

func TestEchoUpdated_RereadFailureEchoesBodyNotError(t *testing.T) {
	id := uuid.New()
	in := &echoRow{Name: "as-sent"}

	w, c := runEcho(t, func(c *gin.Context) {
		EchoUpdated(c, echoGetter{fails: true}, id, in)
	})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (row is committed; must not become 5xx)", w.Code)
	}
	if data := decodeData(t, w.Body.Bytes()); data["name"] != "as-sent" {
		t.Errorf("fallback body name = %v, want as-sent", data["name"])
	}
	if len(c.Errors) != 1 {
		t.Fatalf("re-read error must be attached to c.Errors for logging, got %d", len(c.Errors))
	}
}

// --- RegisterCRUD: skip must be honoured before the FullPutService check ---

// crudOnly has Create/Get/Delete but no Update: RegisterCRUD must panic for
// it unless PUT is skipped.
type crudOnly struct{ echoRow }

func (crudOnly) Create(*echoRow) error             { return nil }
func (s crudOnly) Get(uuid.UUID) (*echoRow, error) { return &s.echoRow, nil }
func (crudOnly) Delete(uuid.UUID) error            { return nil }

// fullPut adds the Update half, satisfying FullPutService.
type fullPut struct{ crudOnly }

func (fullPut) Update(uuid.UUID, *echoRow) error { return nil }

// The D-16 regression: a caller passes http.MethodPut in skip because it
// mounts its own partial-overwrite PUT. The skip map used to be filled
// *after* the FullPutService assertion, so the skip never took effect and
// hub panicked at startup. Skipping PUT must not panic.
func TestRegisterCRUD_SkipPutDoesNotPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rg := gin.New().Group("/api")

	assertNoPanic(t, func() {
		RegisterCRUD[echoRow](rg, "/rows", crudOnly{}, http.MethodPut)
	})
}

// Skipping PUT must also leave the PUT route unregistered, so the caller's
// own handler owns it exclusively.
func TestRegisterCRUD_SkipPutLeavesRouteUnmounted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	rg := r.Group("/api")
	RegisterCRUD[echoRow](rg, "/rows", crudOnly{}, http.MethodPut)

	req := httptest.NewRequest(http.MethodPut, "/api/rows/"+uuid.NewString(), nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("PUT /rows/:id should be unmounted when skipped; got status %d", w.Code)
	}
}

// Without the skip, a service lacking Update must still fail fast: this
// assertion is the guard that catches an accidental half-wired PUT.
func TestRegisterCRUD_NoUpdateAndNoSkipPanics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rg := gin.New().Group("/api")

	defer func() {
		if recover() == nil {
			t.Fatal("RegisterCRUD should panic when PUT is mounted but the service has no Update")
		}
	}()
	RegisterCRUD[echoRow](rg, "/rows", crudOnly{})
}

// A FullPutService needs no skip: PUT is mounted from its Update method.
func TestRegisterCRUD_FullPutNeedsNoSkip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rg := gin.New().Group("/api")

	assertNoPanic(t, func() {
		RegisterCRUD[echoRow](rg, "/rows", fullPut{})
	})
}

func assertNoPanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("unexpected panic: %v", r)
		}
	}()
	fn()
}
