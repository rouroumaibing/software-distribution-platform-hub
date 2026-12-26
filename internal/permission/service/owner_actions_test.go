package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	componentrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	permbrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/repository"
)

// hub#111 (owner side). ownerActions is the §7.4 safety net: it grants
// component-admin to the component's owner "even before an explicit binding
// is created". It used to compare the component's OwnerGroup — a display path
// — against the request's Keycloak group ids, which are a different namespace,
// so a group owner without a binding row got nothing. The fix resolves the
// path to an id at check time through the same resolver the binding services
// use, and never matches on the path itself.
//
// Every test here seeds NO binding row on purpose: with an id-keyed binding
// present, ListMatching already grants the role and ownerActions is irrelevant
// (the first reverse-verify run of this file proved that — the old code passed
// because the binding did the work).

func openOwnerActionsDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=private"), &gorm.Config{
		Logger: logger.Discard,
	})
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	for _, ddl := range []string{
		`CREATE TABLE components (
			id TEXT PRIMARY KEY, service_id TEXT, key TEXT NOT NULL, name TEXT NOT NULL,
			repo_url TEXT NOT NULL, default_branch TEXT, repo_secret_ref TEXT,
			language TEXT, description TEXT, owner_sub TEXT, owner_group TEXT,
			tags TEXT, lifecycle TEXT, created_at DATETIME, updated_at DATETIME,
			deleted_at DATETIME)`,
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

// noRoleMappings is a RoleActionLookup with no API-action mappings: the
// owner tests only need the legacy `actions` JSON on component_roles.
type noRoleMappings struct{}

func (noRoleMappings) ActionsForRole(string, uuid.UUID) ([]string, error) { return nil, nil }
func (noRoleMappings) ActionsForRoles(string, []uuid.UUID) (map[uuid.UUID][]string, error) {
	return map[uuid.UUID][]string{}, nil
}

// seedOwnerComponent seeds the admin role and a component owned by
// ownerSub or ownerGroup (exactly one, as the model requires), with no
// binding row.
func seedOwnerComponent(t *testing.T, db *gorm.DB, ownerSub, ownerGroup string) (componentID uuid.UUID, adminID uuid.UUID) {
	t.Helper()
	adminID = uuid.New()
	if err := db.Create(&models.ComponentRole{ID: adminID, Name: "component-admin",
		Actions: []byte(`["component:read","component:manage"]`), CreatedAt: time.Now()}).Error; err != nil {
		t.Fatalf("seed admin role: %v", err)
	}
	componentID = uuid.New()
	comp := map[string]any{
		"id": componentID.String(), "key": "c1", "name": "c1", "repo_url": "git://x",
		"default_branch": "main", "lifecycle": "active",
		"created_at": time.Now(), "updated_at": time.Now(),
	}
	if ownerSub != "" {
		comp["owner_sub"] = ownerSub
	}
	if ownerGroup != "" {
		comp["owner_group"] = ownerGroup
	}
	if err := db.Table("components").Create(comp).Error; err != nil {
		t.Fatalf("seed component: %v", err)
	}
	return componentID, adminID
}

func newOwnerActionsSvc(db *gorm.DB) *BindingService {
	return NewBindingService(permbrepo.NewBindingRepository(db),
		permbrepo.NewComponentRoleRepository(db), nil, nil, componentrepo.NewComponentRepository(db), noRoleMappings{})
}

// User owners are keyed by Keycloak sub on both sides; the safety net must
// keep working for them (regression guard for the rewrite).
func TestOwnerActions_UserOwnerSafetyNet(t *testing.T) {
	db := openOwnerActionsDB(t)
	componentID, _ := seedOwnerComponent(t, db, "user-sub-1", "")
	svc := newOwnerActionsSvc(db)

	acts, err := svc.ownerActions(componentID, "user-sub-1", nil)
	if err != nil {
		t.Fatalf("ownerActions: %v", err)
	}
	if !contains(acts, "component:manage") {
		t.Fatalf("actions = %v, want component:manage for the owner subject", acts)
	}
	// A different subject is not the owner.
	acts, err = svc.ownerActions(componentID, "user-sub-2", nil)
	if err != nil {
		t.Fatalf("ownerActions: %v", err)
	}
	if len(acts) != 0 {
		t.Fatalf("actions = %v, want none for a non-owner subject", acts)
	}
}

// A group owner with no binding row is matched through the Keycloak id that
// the path resolves to, never through the path string itself.
func TestOwnerActions_GroupOwnerMatchedById(t *testing.T) {
	db := openOwnerActionsDB(t)
	componentID, _ := seedOwnerComponent(t, db, "", "/org-a/team-x")
	svc := newOwnerActionsSvc(db)
	svc.SetGroupIDResolver(&stubGroupResolver{ids: map[string]string{"/org-a/team-x": "kc-team-x"}})

	acts, err := svc.ownerActions(componentID, "some-user", []string{"kc-other", "kc-team-x"})
	if err != nil {
		t.Fatalf("ownerActions: %v", err)
	}
	if !contains(acts, "component:manage") {
		t.Fatalf("actions = %v, want component:manage via group owner id match", acts)
	}
	// The path itself must never be a match key: a request whose "group ids"
	// happen to contain the path grants nothing.
	acts, err = svc.ownerActions(componentID, "some-user", []string{"/org-a/team-x"})
	if err != nil {
		t.Fatalf("ownerActions: %v", err)
	}
	if len(acts) != 0 {
		t.Fatalf("actions = %v, want none: path must not match a group owner", acts)
	}
}

// Without a resolver the group branch fails closed: no owner grant, no error
// surfaced as a permission (ResolveComponentActions logs and continues).
func TestOwnerActions_GroupOwnerWithoutResolverGrantsNothing(t *testing.T) {
	db := openOwnerActionsDB(t)
	componentID, _ := seedOwnerComponent(t, db, "", "/org-a/team-x")
	svc := newOwnerActionsSvc(db) // no resolver

	acts, err := svc.ownerActions(componentID, "some-user", []string{"kc-team-x"})
	if err != nil {
		t.Fatalf("ownerActions: %v", err)
	}
	if len(acts) != 0 {
		t.Fatalf("actions = %v, want none when no resolver is wired", acts)
	}
}
