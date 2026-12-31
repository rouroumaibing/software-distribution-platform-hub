package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	permbrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/repository"
)

// hub#111: bindOwner wrote group-owner rows through the repository with an
// empty SubjectKCID. ListMatching joins group bindings on subject_kc_id only,
// so such a row never granted anything. The fix resolves the KC id at write
// time (same invariant as permission/service.BindingService.Create). These
// tests pin: (1) group owner → id-keyed row, (2) user owner → unchanged,
// (3) unresolvable group → no row at all (fail-closed, component survives).

// fakeGroupResolver is a static path → id table. Unknown paths return
// ("", nil) — the real kcAdmin's "group does not exist" shape — so the
// id=="" branch in resolveGroupKCID is what gets exercised, not the
// transport-error branch.
type fakeGroupResolver map[string]string

func (f fakeGroupResolver) GetGroupByName(_ context.Context, path string) (string, error) {
	return f[path], nil
}

// unreachableResolver models a Keycloak that cannot be reached.
type unreachableResolver struct{}

func (unreachableResolver) GetGroupByName(context.Context, string) (string, error) {
	return "", errors.New("dial tcp: connection refused")
}

// bindOwnerStore is the minimal ComponentStore: bindOwner only reads GetOrgID.
type bindOwnerStore struct{ ComponentStore }

func (bindOwnerStore) GetOrgID(uuid.UUID) (uuid.UUID, error) { return uuid.Nil, nil }

func openBindOwnerDB(t *testing.T) *gorm.DB {
	t.Helper()
	// 唯一 DSN：每个测试拿到独立内存库，避免 cache=shared 跨测试串表。
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=private"), &gorm.Config{
		Logger: logger.Discard,
	})
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	// sqlite 测试不走 AutoMigrate（gen_random_uuid() 是 PG 专属）；手写 DDL，ID 在 Go 侧生成。
	for _, ddl := range []string{
		`CREATE TABLE component_roles (
			id TEXT PRIMARY KEY, org_id TEXT, name TEXT NOT NULL,
			description TEXT, actions BLOB NOT NULL DEFAULT '[]',
			is_system INTEGER NOT NULL DEFAULT 0, created_at DATETIME)`,
		`CREATE TABLE component_role_bindings (
			id TEXT PRIMARY KEY, component_id TEXT NOT NULL, org_id TEXT,
			subject_type TEXT, subject_id TEXT, subject_kc_id TEXT,
			component_role_id TEXT, granted_by TEXT, granted_at DATETIME,
			expires_at DATETIME)`,
	} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("ddl: %v", err)
		}
	}
	return db
}

func seedAdminRole(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	id := uuid.New()
	role := permmodels.ComponentRole{ID: id, Name: "component-admin", Actions: []byte(`["component:read"]`), CreatedAt: time.Now()}
	if err := db.Create(&role).Error; err != nil {
		t.Fatalf("seed role: %v", err)
	}
	return id
}

func newBindOwnerSvc(t *testing.T, resolver GroupIDResolver) (*ComponentService, *gorm.DB) {
	t.Helper()
	db := openBindOwnerDB(t)
	seedAdminRole(t, db)
	svc := NewComponentService(bindOwnerStore{}, permbrepo.NewBindingRepository(db),
		permbrepo.NewComponentRoleRepository(db), nil).WithGroupResolver(resolver)
	return svc, db
}

func groupOwnerComponent() *models.Component {
	g := "/org-a/team-x"
	return &models.Component{ID: uuid.New(), Name: "c1", OwnerGroup: &g}
}

func loadBindings(t *testing.T, db *gorm.DB, componentID uuid.UUID) []permmodels.ComponentRoleBinding {
	t.Helper()
	var rows []permmodels.ComponentRoleBinding
	if err := db.Where("component_id = ?", componentID.String()).Find(&rows).Error; err != nil {
		t.Fatalf("load bindings: %v", err)
	}
	return rows
}

func TestBindOwner_GroupOwnerWritesKCID(t *testing.T) {
	svc, db := newBindOwnerSvc(t, fakeGroupResolver{"/org-a/team-x": "kc-uuid-1"})
	c := groupOwnerComponent()
	if err := svc.bindOwner(c); err != nil {
		t.Fatalf("bindOwner: %v", err)
	}
	rows := loadBindings(t, db, c.ID)
	if len(rows) != 1 {
		t.Fatalf("bindings = %d, want 1", len(rows))
	}
	if rows[0].SubjectType != "group" || rows[0].SubjectID != "/org-a/team-x" {
		t.Fatalf("subject = %s/%s, want group//org-a/team-x", rows[0].SubjectType, rows[0].SubjectID)
	}
	if rows[0].SubjectKCID != "kc-uuid-1" {
		t.Fatalf("subject_kc_id = %q, want kc-uuid-1 (path-keyed row would never match ListMatching)", rows[0].SubjectKCID)
	}
}

func TestBindOwner_UserOwnerUnchanged(t *testing.T) {
	svc, db := newBindOwnerSvc(t, nil) // resolver irrelevant for user owners
	sub := "user-sub-1"
	c := &models.Component{ID: uuid.New(), Name: "c2", OwnerSub: &sub}
	if err := svc.bindOwner(c); err != nil {
		t.Fatalf("bindOwner: %v", err)
	}
	rows := loadBindings(t, db, c.ID)
	if len(rows) != 1 {
		t.Fatalf("bindings = %d, want 1", len(rows))
	}
	if rows[0].SubjectType != "user" || rows[0].SubjectID != sub || rows[0].SubjectKCID != "" {
		t.Fatalf("row = %+v, want user/%s with empty kc id", rows[0], sub)
	}
}

func TestBindOwner_UnresolvableGroupFailsClosed(t *testing.T) {
	svc, db := newBindOwnerSvc(t, fakeGroupResolver{}) // path not in table
	c := groupOwnerComponent()
	err := svc.bindOwner(c)
	if err == nil {
		t.Fatal("bindOwner succeeded for an unresolvable group; want fail-closed error")
	}
	var ae *common.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("err = %T (%v), want *common.APIError", err, err)
	}
	if ae.Code != 404 {
		t.Fatalf("code = %d, want 404 (group not found in identity provider)", ae.Code)
	}
	if rows := loadBindings(t, db, c.ID); len(rows) != 0 {
		t.Fatalf("bindings = %d, want 0 (no path-keyed row may be stored)", len(rows))
	}
}

func TestBindOwner_KeycloakUnreachableFailsClosed(t *testing.T) {
	svc, db := newBindOwnerSvc(t, unreachableResolver{})
	c := groupOwnerComponent()
	err := svc.bindOwner(c)
	if err == nil {
		t.Fatal("bindOwner succeeded with Keycloak unreachable; want fail-closed error")
	}
	var ae *common.APIError
	if !errors.As(err, &ae) || ae.Code != 502 {
		t.Fatalf("err = %v, want 502 APIError (cannot resolve group in identity provider)", err)
	}
	if rows := loadBindings(t, db, c.ID); len(rows) != 0 {
		t.Fatalf("bindings = %d, want 0", len(rows))
	}
}

func TestBindOwner_NoResolverFailsClosed(t *testing.T) {
	svc, db := newBindOwnerSvc(t, nil)
	c := groupOwnerComponent()
	err := svc.bindOwner(c)
	if err == nil {
		t.Fatal("bindOwner succeeded without a resolver; want fail-closed error")
	}
	var ae *common.APIError
	if !errors.As(err, &ae) || ae.Code != 503 {
		t.Fatalf("err = %v, want 503 APIError (resolver not configured)", err)
	}
	if rows := loadBindings(t, db, c.ID); len(rows) != 0 {
		t.Fatalf("bindings = %d, want 0", len(rows))
	}
}

func TestCreate_BindFailureIsNonFatal(t *testing.T) {
	// Create must survive a bindOwner failure: the component row is already
	// committed, and an owner-bind problem must not roll it back.
	db := openBindOwnerDB(t)
	seedAdminRole(t, db)
	store := &recordingComponentStore{}
	svc := NewComponentService(store, permbrepo.NewBindingRepository(db),
		permbrepo.NewComponentRoleRepository(db), nil) // no resolver → bind fails
	c := groupOwnerComponent()
	if err := svc.Create(c); err != nil {
		t.Fatalf("Create: %v (bind failure must be non-fatal)", err)
	}
	if !store.created {
		t.Fatal("component was not created")
	}
}

type recordingComponentStore struct {
	ComponentStore
	created bool
}

func (r *recordingComponentStore) Create(c *models.Component) error {
	r.created = true
	return nil
}
func (r *recordingComponentStore) GetOrgID(uuid.UUID) (uuid.UUID, error) { return uuid.Nil, nil }
func (r *recordingComponentStore) ServiceGroupIDOf(uuid.UUID) (uuid.UUID, error) {
	return uuid.Nil, nil
}
