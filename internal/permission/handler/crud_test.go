package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
)

// fakeComponentRoleStore is an in-memory ComponentRoleStore so the handler
// tests below can drive the real service + handler pair and pin the HTTP
// surface (status code + envelope) that the crud.go helpers produce.
type fakeComponentRoleStore struct {
	roles    map[uuid.UUID]*models.ComponentRole
	nextID   uuid.UUID
	getCalls int
}

func newFakeComponentRoleStore() *fakeComponentRoleStore {
	return &fakeComponentRoleStore{roles: map[uuid.UUID]*models.ComponentRole{}}
}

func (s *fakeComponentRoleStore) List() ([]models.ComponentRole, error) {
	out := make([]models.ComponentRole, 0, len(s.roles))
	for _, r := range s.roles {
		out = append(out, *r)
	}
	return out, nil
}

func (s *fakeComponentRoleStore) GetByID(id uuid.UUID) (*models.ComponentRole, error) {
	s.getCalls++
	r, ok := s.roles[id]
	if !ok {
		return nil, errors.New("record not found")
	}
	cp := *r
	return &cp, nil
}

func (s *fakeComponentRoleStore) GetByNameInOrg(orgID *uuid.UUID, name string) (*models.ComponentRole, error) {
	for _, r := range s.roles {
		if r.Name == name {
			cp := *r
			return &cp, nil
		}
	}
	return nil, errors.New("record not found")
}

func (s *fakeComponentRoleStore) Create(item *models.ComponentRole) error {
	if item.ID == uuid.Nil {
		item.ID = uuid.New()
	}
	cp := *item
	s.roles[item.ID] = &cp
	return nil
}

func (s *fakeComponentRoleStore) Update(item *models.ComponentRole) error {
	if _, ok := s.roles[item.ID]; !ok {
		return errors.New("record not found")
	}
	cp := *item
	s.roles[item.ID] = &cp
	return nil
}

func (s *fakeComponentRoleStore) Delete(id uuid.UUID) error {
	if _, ok := s.roles[id]; !ok {
		return errors.New("record not found")
	}
	delete(s.roles, id)
	return nil
}

func (s *fakeComponentRoleStore) CountBindings(roleID uuid.UUID) (int64, error) {
	return 0, nil
}

// roleRouter mounts the component-role handler exactly like production does
// (read surface + admin surface) so the tests exercise the real route table.
func roleRouter(store *fakeComponentRoleStore) *gin.Engine {
	h := NewComponentRoleHandler(service.NewComponentRoleService(store))
	r := gin.New()
	api := r.Group("/api/v1")
	h.RegisterRoutes(api)
	h.RegisterAdminRoutes(api)
	return r
}

func decodeEnvelope(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("response is not a JSON envelope: %v\nbody=%s", err, w.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(env.Data, &m); err != nil {
		t.Fatalf("envelope data is not an object: %v\ndata=%s", err, string(env.Data))
	}
	return m
}

func TestComponentRoleCrud_Get(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newFakeComponentRoleStore()
	role := &models.ComponentRole{Name: "viewer", Description: "d"}
	if err := store.Create(role); err != nil {
		t.Fatal(err)
	}
	r := roleRouter(store)

	// Found: 200 + the row.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/component-roles/"+role.ID.String(), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET found: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	if got := decodeEnvelope(t, w)["name"]; got != "viewer" {
		t.Fatalf("GET found: name = %v, want viewer", got)
	}

	// Bad uuid: 400, service not consulted.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/component-roles/not-a-uuid", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("GET bad id: want 400, got %d", w.Code)
	}
	if store.getCalls != 1 {
		t.Fatalf("GET bad id must not reach the store, getCalls=%d", store.getCalls)
	}

	// Missing row: 404 via failPermission mapping the service's APIError.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/component-roles/"+uuid.New().String(), nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET missing: want 404, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestComponentRoleCrud_Create(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newFakeComponentRoleStore()
	r := roleRouter(store)

	w := httptest.NewRecorder()
	body := `{"name":"editor","description":"can edit","actions":["console:overview:view"]}`
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/component-roles", strings.NewReader(body)))
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: want 201, got %d body=%s", w.Code, w.Body.String())
	}
	if got := decodeEnvelope(t, w)["name"]; got != "editor" {
		t.Fatalf("POST: echoed name = %v, want editor", got)
	}
	if len(store.roles) != 1 {
		t.Fatalf("POST: store has %d roles, want 1", len(store.roles))
	}

	// Invalid body: 400, nothing stored.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/component-roles", strings.NewReader(`{not json`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST bad body: want 400, got %d", w.Code)
	}
	if len(store.roles) != 1 {
		t.Fatalf("POST bad body must not store anything, got %d", len(store.roles))
	}

	// Service-level validation (empty name) surfaces as 400 through failPermission.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/component-roles", strings.NewReader(`{"name":""}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST empty name: want 400, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestComponentRoleCrud_Update(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newFakeComponentRoleStore()
	role := &models.ComponentRole{Name: "viewer", Description: "d"}
	if err := store.Create(role); err != nil {
		t.Fatal(err)
	}
	r := roleRouter(store)

	w := httptest.NewRecorder()
	body := `{"name":"viewer-2","description":"renamed","actions":["console:overview:view"]}`
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/v1/component-roles/"+role.ID.String(), strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: want 200, got %d body=%s", w.Code, w.Body.String())
	}
	m := decodeEnvelope(t, w)
	if m["name"] != "viewer-2" || m["description"] != "renamed" {
		t.Fatalf("PUT: response must echo stored state, got %v", m)
	}
	if store.roles[role.ID].Name != "viewer-2" {
		t.Fatalf("PUT: store not updated, name=%q", store.roles[role.ID].Name)
	}

	// Bad uuid: 400.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/v1/component-roles/nope", strings.NewReader(body)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PUT bad id: want 400, got %d", w.Code)
	}
}

func TestComponentRoleCrud_Delete(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newFakeComponentRoleStore()
	role := &models.ComponentRole{Name: "viewer"}
	if err := store.Create(role); err != nil {
		t.Fatal(err)
	}
	r := roleRouter(store)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/component-roles/"+role.ID.String(), nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE: want 204, got %d body=%s", w.Code, w.Body.String())
	}
	if _, ok := store.roles[role.ID]; ok {
		t.Fatal("DELETE: row still present in store")
	}
	if strings.TrimSpace(w.Body.String()) != "" {
		t.Fatalf("DELETE: 204 must carry no body, got %q", w.Body.String())
	}
}
