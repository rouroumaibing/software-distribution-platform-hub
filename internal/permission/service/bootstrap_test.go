package service

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// Legacy fixed IDs that the seed must not emit. Generated UUIDs are expected.
const (
	legacyFixedRoleID    = "f1000000-0000-0000-0000-000000000001"
	legacyFixedBindingID = "f3000000-0000-0000-0000-000000000001"
)

func bindingNaturalKey(subjectType, subjectID string, roleID uuid.UUID) string {
	return subjectType + "|" + subjectID + "|" + roleID.String()
}

// bootstrapRoleStub implements bootstrapRoleStore. Create fills a missing ID,
// mirroring the database's gen_random_uuid() default.
type bootstrapRoleStub struct {
	byName      map[string]*models.PlatformRole
	createErr   error
	createCalls int
}

func newBootstrapRoleStub() *bootstrapRoleStub {
	return &bootstrapRoleStub{byName: map[string]*models.PlatformRole{}}
}

func (s *bootstrapRoleStub) GetByName(name string) (*models.PlatformRole, error) {
	if r, ok := s.byName[name]; ok {
		return r, nil
	}
	return nil, errStubMissing
}

func (s *bootstrapRoleStub) Create(item *models.PlatformRole) error {
	s.createCalls++
	if s.createErr != nil {
		return s.createErr
	}
	if item.ID == uuid.Nil {
		item.ID = uuid.New()
	}
	s.byName[item.Name] = item
	return nil
}

// bootstrapBindingStub implements bootstrapBindingStore. It dedups on the
// same natural key as the repository's ExistsActive and fills a missing ID.
type bootstrapBindingStub struct {
	byKey       map[string]*models.PlatformRoleBinding
	createErr   error
	createCalls int
}

func newBootstrapBindingStub() *bootstrapBindingStub {
	return &bootstrapBindingStub{byKey: map[string]*models.PlatformRoleBinding{}}
}

// ExistsActive receives the subject *key*: the Keycloak group id for group
// rows, the `sub` for user rows — the same key the repository dedups on.
func (s *bootstrapBindingStub) ExistsActive(_ *uuid.UUID, subjectType, subjectKey string, roleID uuid.UUID) (bool, error) {
	_, ok := s.byKey[bindingNaturalKey(subjectType, subjectKey, roleID)]
	return ok, nil
}

func (s *bootstrapBindingStub) Create(item *models.PlatformRoleBinding) error {
	s.createCalls++
	if s.createErr != nil {
		return s.createErr
	}
	if item.ID == uuid.Nil {
		item.ID = uuid.New()
	}
	key := item.SubjectID
	if item.SubjectType == SubjectTypeGroup {
		key = item.SubjectKCID
	}
	s.byKey[bindingNaturalKey(item.SubjectType, key, item.PlatformRoleID)] = item
	return nil
}

// stubGroupResolver is a GroupIDResolver with a fixed path → id table.
type stubGroupResolver struct {
	ids   map[string]string
	calls []string
	err   error
}

func (s *stubGroupResolver) GetGroupByName(_ context.Context, path string) (string, error) {
	s.calls = append(s.calls, path)
	if s.err != nil {
		return "", s.err
	}
	return s.ids[path], nil
}

const stubAdminKCID = "kc-admin-group-id"

func newAdminResolver() *stubGroupResolver {
	return &stubGroupResolver{ids: map[string]string{builtinAdminGroup: stubAdminKCID}}
}

func TestEnsureBuiltinPlatformRBAC_SeedsRoleAndBinding(t *testing.T) {
	roles := newBootstrapRoleStub()
	bindings := newBootstrapBindingStub()

	if err := EnsureBuiltinPlatformRBAC(context.Background(), roles, bindings, newAdminResolver()); err != nil {
		t.Fatalf("EnsureBuiltinPlatformRBAC: %v", err)
	}
	role := roles.byName[BuiltinPlatformAdminRoleName]
	if role == nil {
		t.Fatal("built-in admin role was not created")
	}
	if !role.IsSystem {
		t.Fatal("built-in role must be flagged IsSystem")
	}
	if role.ID == uuid.Nil || role.ID.String() == legacyFixedRoleID {
		t.Fatalf("role id = %s, want a generated UUID", role.ID)
	}
	b := bindings.byKey[bindingNaturalKey(SubjectTypeGroup, stubAdminKCID, role.ID)]
	if b == nil {
		t.Fatal("bootstrap admin group binding was not created")
	}
	if b.ID == uuid.Nil || b.ID.String() == legacyFixedBindingID {
		t.Fatalf("binding id = %s, want a generated UUID", b.ID)
	}
	if b.SubjectType != SubjectTypeGroup || b.SubjectID != builtinAdminGroup {
		t.Fatalf("binding subject = %s/%s, want group/%s", b.SubjectType, b.SubjectID, builtinAdminGroup)
	}
	if b.SubjectKCID != stubAdminKCID {
		t.Fatalf("binding subject_kc_id = %q, want the resolved /admin id %q", b.SubjectKCID, stubAdminKCID)
	}
	if b.PlatformRoleID != role.ID {
		t.Fatal("binding does not point at the built-in role")
	}
}

// TestEnsureBuiltinPlatformRBAC_FailsWithoutResolvableAdminGroup: the admin
// grant is id-keyed, so a realm without a resolvable /admin group must fail
// the seed instead of writing a row that can never match a request.
func TestEnsureBuiltinPlatformRBAC_FailsWithoutResolvableAdminGroup(t *testing.T) {
	roles := newBootstrapRoleStub()
	bindings := newBootstrapBindingStub()

	if err := EnsureBuiltinPlatformRBAC(context.Background(), roles, bindings, &stubGroupResolver{}); err == nil {
		t.Fatal("seed must fail when /admin cannot be resolved to a group id")
	}
	if bindings.createCalls != 0 {
		t.Fatalf("binding created %d time(s) despite unresolvable admin group", bindings.createCalls)
	}
	if err := EnsureBuiltinPlatformRBAC(context.Background(), roles, bindings, nil); err == nil {
		t.Fatal("seed must fail when no resolver is wired")
	}
}

func TestEnsureBuiltinPlatformViewerRole_SeedsAndIsIdempotent(t *testing.T) {
	roles := newBootstrapRoleStub()
	for i := 0; i < 2; i++ {
		if err := EnsureBuiltinPlatformViewerRole(roles); err != nil {
			t.Fatalf("viewer seed run %d: %v", i, err)
		}
	}
	role := roles.byName[BuiltinPlatformViewerRoleName]
	if role == nil || !role.IsSystem {
		t.Fatal("built-in viewer role was not seeded as a system role")
	}
	if roles.createCalls != 1 {
		t.Fatalf("viewer role create called %d times, want 1", roles.createCalls)
	}
	if string(role.Actions) != builtinPlatformViewerActionsJSON {
		t.Fatalf("viewer actions = %s, want %s", role.Actions, builtinPlatformViewerActionsJSON)
	}
}

func TestEnsureBuiltinPlatformRBAC_IsIdempotent(t *testing.T) {
	roles := newBootstrapRoleStub()
	bindings := newBootstrapBindingStub()

	for i := 0; i < 3; i++ {
		if err := EnsureBuiltinPlatformRBAC(context.Background(), roles, bindings, newAdminResolver()); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if roles.createCalls != 1 {
		t.Fatalf("role create called %d times, want 1", roles.createCalls)
	}
	if bindings.createCalls != 1 {
		t.Fatalf("binding create called %d times, want 1", bindings.createCalls)
	}
}

func TestEnsureBuiltinPlatformRBAC_DoesNotOverwriteExisting(t *testing.T) {
	roles := newBootstrapRoleStub()
	bindings := newBootstrapBindingStub()
	custom := &models.PlatformRole{ID: uuid.New(), Name: BuiltinPlatformAdminRoleName, Description: "custom"}
	roles.byName[BuiltinPlatformAdminRoleName] = custom

	if err := EnsureBuiltinPlatformRBAC(context.Background(), roles, bindings, newAdminResolver()); err != nil {
		t.Fatalf("EnsureBuiltinPlatformRBAC: %v", err)
	}
	if roles.createCalls != 0 {
		t.Fatal("existing role must not be recreated")
	}
	b := bindings.byKey[bindingNaturalKey(SubjectTypeGroup, stubAdminKCID, custom.ID)]
	if b == nil || b.PlatformRoleID != custom.ID {
		t.Fatal("binding must point at the pre-existing role")
	}
}

func TestEnsureBuiltinPlatformRBAC_ReadWriteRaceRecovers(t *testing.T) {
	// Another replica inserts the role between our read and write: the name
	// read misses once, Create fails, and the follow-up read finds the row.
	// The binding is then deduped against that surviving role's ID.
	racedRole := &models.PlatformRole{ID: uuid.New(), Name: BuiltinPlatformAdminRoleName}
	raceRoles := &raceRoleStub{role: racedRole}
	raceBindings := &raceBindingStub{exists: true}

	if err := EnsureBuiltinPlatformRBAC(context.Background(), raceRoles, raceBindings, newAdminResolver()); err != nil {
		t.Fatalf("race recovery: %v", err)
	}
	if raceBindings.checkedRoleID != racedRole.ID {
		t.Fatal("binding race check must use the surviving role's ID")
	}
	if raceBindings.checkedSubject != stubAdminKCID {
		t.Fatalf("binding race check keyed on %q, want the /admin group id", raceBindings.checkedSubject)
	}
}

// raceRoleStub reports a miss on the first name lookup, fails the create,
// then reports the row another replica inserted.
type raceRoleStub struct {
	calls int
	role  *models.PlatformRole
}

func (s *raceRoleStub) GetByName(string) (*models.PlatformRole, error) {
	s.calls++
	if s.calls == 1 {
		return nil, errStubMissing
	}
	return s.role, nil
}
func (s *raceRoleStub) Create(*models.PlatformRole) error { return errStubMissing }

// raceBindingStub reports no active grant, fails the create, then reports the
// grant another replica inserted on the follow-up check.
type raceBindingStub struct {
	calls          int
	exists         bool
	checkedRoleID  uuid.UUID
	checkedSubject string
}

func (s *raceBindingStub) ExistsActive(_ *uuid.UUID, _, subjectKey string, roleID uuid.UUID) (bool, error) {
	s.calls++
	s.checkedRoleID = roleID
	s.checkedSubject = subjectKey
	if s.calls == 1 {
		return false, nil
	}
	return s.exists, nil
}
func (s *raceBindingStub) Create(*models.PlatformRoleBinding) error { return errStubMissing }

// componentRoleSeedStub implements componentRoleSeedStore. Create fills a
// missing ID, mirroring the database's gen_random_uuid() default.
type componentRoleSeedStub struct {
	byName      map[string]*models.ComponentRole
	createCalls int
}

func newComponentRoleSeedStub() *componentRoleSeedStub {
	return &componentRoleSeedStub{byName: map[string]*models.ComponentRole{}}
}

func (s *componentRoleSeedStub) GetByName(name string) (*models.ComponentRole, error) {
	if r, ok := s.byName[name]; ok {
		return r, nil
	}
	return nil, errStubMissing
}

func (s *componentRoleSeedStub) Create(item *models.ComponentRole) error {
	s.createCalls++
	if item.ID == uuid.Nil {
		item.ID = uuid.New()
	}
	s.byName[item.Name] = item
	return nil
}

func TestEnsureBuiltinComponentRoles_SeedsFourAndIsIdempotent(t *testing.T) {
	store := newComponentRoleSeedStub()
	if err := EnsureBuiltinComponentRoles(store); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if store.createCalls != 4 {
		t.Fatalf("expected 4 built-in roles seeded, got %d", store.createCalls)
	}
	for _, name := range []string{
		BuiltinComponentViewerRoleName, BuiltinComponentEditorRoleName,
		BuiltinComponentApproverRoleName, BuiltinComponentAdminRoleName,
	} {
		r, ok := store.byName[name]
		if !ok {
			t.Fatalf("missing built-in role %s", name)
		}
		if !r.IsSystem {
			t.Fatalf("built-in role %s must be system", name)
		}
		if len(r.Actions) == 0 || string(r.Actions) == "[]" {
			t.Fatalf("built-in role %s has empty actions", name)
		}
	}
	// Idempotence: a second pass must not create or overwrite existing roles.
	adminBefore := store.byName[BuiltinComponentAdminRoleName]
	adminBefore.Description = "locally edited"
	if err := EnsureBuiltinComponentRoles(store); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if store.createCalls != 4 {
		t.Fatalf("idempotence: expected no extra creates, got %d total", store.createCalls)
	}
	if store.byName[BuiltinComponentAdminRoleName].Description != "locally edited" {
		t.Fatal("idempotence: existing role was overwritten")
	}
}

func TestEnsureBuiltinComponentRoles_AdminHasTriggerAndRead(t *testing.T) {
	store := newComponentRoleSeedStub()
	if err := EnsureBuiltinComponentRoles(store); err != nil {
		t.Fatalf("seed: %v", err)
	}
	admin := string(store.byName[BuiltinComponentAdminRoleName].Actions)
	for _, action := range []string{"component:component:read", "pipeline:pipeline:read", "pipeline:pipeline:trigger", "artifact:artifact:read", "pipeline:approval:approve"} {
		if !strings.Contains(admin, `"`+action+`"`) {
			t.Fatalf("component-admin missing action %s: %s", action, admin)
		}
	}
}
