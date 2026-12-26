package service

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	componentrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/repository"
)

// ComponentBindingStore is the persistence surface BindingService needs for
// component grants. It exists so Create's group-authorisation path can be
// unit-tested with a fake: a test must be able to assert that a rejected
// group path never reaches persistence, which a *repository.BindingRepository
// (a concrete gorm type) cannot express.
type ComponentBindingStore interface {
	Create(b *models.ComponentRoleBinding) error
	Delete(id uuid.UUID) error
	ListByComponentID(componentID uuid.UUID) ([]models.ComponentRoleBinding, error)
	ListMatching(componentID uuid.UUID, subject string, groups []string) ([]models.ComponentRoleBinding, error)
}

type BindingService struct {
	repo              ComponentBindingStore
	componentRoleRepo *repository.ComponentRoleRepository
	platformRoleRepo  *repository.PlatformRoleRepository
	platformBindRepo  *repository.PlatformRoleBindingRepository
	componentRepo     *componentrepo.ComponentRepository
	groupIDResolver   GroupIDResolver
	// roleActions is the reviewable role→action registry
	// (ACCOUNT-PERMISSION-MODEL §5.1③). Optional (nil-safe): when wired, the
	// effective action set is the union of each role's `actions` JSON and its
	// registered mappings, so the registry is a consulted source rather than a
	// decorative mirror.
	roleActions RoleActionLookup
}

// NewBindingService wires the authorization service. It does not take the
// V1 `roles` repository: component_role_bindings has no role_id column (D3),
// so there is no per-role-permission branch to resolve — subjects are named
// by SubjectID alone.
func NewBindingService(
	repo ComponentBindingStore,
	componentRoleRepo *repository.ComponentRoleRepository,
	platformRoleRepo *repository.PlatformRoleRepository,
	platformBindRepo *repository.PlatformRoleBindingRepository,
	componentRepo *componentrepo.ComponentRepository,
	roleActions RoleActionLookup,
) *BindingService {
	return &BindingService{
		repo:              repo,
		componentRoleRepo: componentRoleRepo,
		platformRoleRepo:  platformRoleRepo,
		platformBindRepo:  platformBindRepo,
		componentRepo:     componentRepo,
		roleActions:       roleActions,
	}
}

// SetGroupIDResolver injects the Keycloak group-path → id resolver used when a
// group binding is created. It is a setter because the Keycloak admin client
// is built after the permission services in main; until it is called, group
// grants cannot be created (fail-closed), user grants are unaffected.
func (s *BindingService) SetGroupIDResolver(r GroupIDResolver) { s.groupIDResolver = r }

// Create validates the subject shape and inserts a component binding. Group
// subjects are resolved to their Keycloak group id at write time so the row is
// id-keyed from the start: no path-matching window, and a same-name group
// recreated later can never inherit the grant.
func (s *BindingService) Create(ctx context.Context, b *models.ComponentRoleBinding) error {
	if b.SubjectType == SubjectTypeGroup {
		if err := resolveGroupKCID(ctx, s.groupIDResolver, &b.SubjectKCID, b.SubjectID); err != nil {
			return err
		}
	}
	return s.repo.Create(b)
}

func (s *BindingService) ListByComponent(componentID uuid.UUID) ([]models.ComponentRoleBinding, error) {
	return s.repo.ListByComponentID(componentID)
}

func (s *BindingService) Delete(id uuid.UUID) error { return s.repo.Delete(id) }

// unmarshalActions decodes a role's actions JSON column into a string slice.
func unmarshalActions(raw []byte) []string {
	var acts []string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &acts)
	}
	return acts
}

// ResolveComponentActions returns the effective set of component-scoped
// actions the subject (Keycloak `sub` + Keycloak groups) holds on a component,
// merging every matching ComponentRoleBinding (§7 subject model), the
// role→action registry (§5.1③) and the component-owner override (§7.4).
// Duplicate actions are collapsed.
//
// The V1 legacy resolution path is gone: D3 dropped component_role_bindings
// .user_id/.role_id together with the local `users` table, so every binding
// the query can return is already a §7 subject binding.
func (s *BindingService) ResolveComponentActions(componentID uuid.UUID, subject string, groups []string) ([]string, error) {
	seen := map[string]struct{}{}
	var actions []string
	add := func(a []string) {
		for _, x := range a {
			if _, ok := seen[x]; !ok {
				seen[x] = struct{}{}
				actions = append(actions, x)
			}
		}
	}

	bindings, err := s.repo.ListMatching(componentID, subject, groups)
	if err != nil {
		return nil, err
	}
	// Resolve every referenced role in two batched queries instead of two
	// SELECTs per binding (#88): the role rows carry the legacy actions
	// JSON, the mapping registry carries the reviewable API actions.
	roleIDs := make([]uuid.UUID, 0, len(bindings))
	for _, b := range bindings {
		if b.ComponentRoleID != nil {
			roleIDs = append(roleIDs, *b.ComponentRoleID)
		}
	}
	roles, _ := s.componentRoleRepo.ListByIDs(roleIDs)
	mapped, _ := s.roleActions.ActionsForRoles("component", roleIDs)
	for _, b := range bindings {
		if b.ComponentRoleID == nil {
			continue
		}
		if cr, ok := roles[*b.ComponentRoleID]; ok {
			add(unmarshalActions(cr.Actions))
		}
		add(mapped[*b.ComponentRoleID])
	}

	// Owner override (§7.4): the component owner (subject or group) gets the
	// full component-admin action set even before an explicit binding is
	// created (P3b auto-binds the owner too, this is the safety net).
	if ownerActs, oerr := s.ownerActions(componentID, subject, groups); oerr == nil {
		add(ownerActs)
	}
	return actions, nil
}

// ownerActions returns the component-admin action set when the subject is the
// component's owner, else nil. OwnerSub holds a Keycloak `sub` (§5.3), so the
// comparison is a plain string equality against the request subject — the
// local-uuid comparison D3 removed.
//
// Group owners are matched by Keycloak group id, never by the OwnerGroup
// path: the path is a display string in a different namespace from the
// request's group ids, and matching on it would let a same-name group
// recreated in Keycloak inherit the owner grant (the B4 window). The id comes
// from the owner's id-keyed binding row when one exists, else from resolving
// the path through the group resolver at check time (this is the §7.4 safety
// net: it must work before any binding row is created). No resolver and no
// binding row ⇒ no grant (fail-closed).
func (s *BindingService) ownerActions(componentID uuid.UUID, subject string, groups []string) ([]string, error) {
	if s.componentRepo == nil {
		return nil, nil
	}
	c, err := s.componentRepo.GetByID(componentID)
	if err != nil {
		return nil, err
	}
	isOwner := c.OwnerSub != nil && *c.OwnerSub == subject
	if !isOwner && c.OwnerGroup != nil {
		isOwner = s.subjectInOwnerGroup(componentID, *c.OwnerGroup, subject, groups)
	}
	if !isOwner {
		return nil, nil
	}
	admin, err := s.componentRoleRepo.GetByName("component-admin")
	if err != nil {
		return nil, err
	}
	return unmarshalActions(admin.Actions), nil
}

// subjectInOwnerGroup reports whether the request subject belongs to the
// component's owner group. Two id sources, either suffices:
//  1. the owner's id-keyed binding row (written by the owner auto-bind, hub#111),
//     matched through ListMatching so the check honors exactly the rows the
//     permission resolution itself honors;
//  2. the path resolved to its current Keycloak id through the group resolver
//     — the safety-net case where no binding row exists yet.
//
// The path string itself is never compared against `groups`.
func (s *BindingService) subjectInOwnerGroup(componentID uuid.UUID, ownerGroupPath, subject string, groups []string) bool {
	if rows, err := s.repo.ListMatching(componentID, subject, groups); err == nil {
		for _, b := range rows {
			if b.SubjectType == SubjectTypeGroup && b.SubjectKCID != "" && contains(groups, b.SubjectKCID) {
				return true
			}
		}
	}
	if s.groupIDResolver == nil {
		return false
	}
	id, err := s.groupIDResolver.GetGroupByName(context.Background(), ownerGroupPath)
	if err != nil || id == "" {
		return false
	}
	return contains(groups, id)
}

func contains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

// HasPermission is what middleware calls to authorize a request: does this
// subject's effective role set on this component include the requested §7
// action (DATA-MODEL §7.3)?
func (s *BindingService) HasPermission(componentID uuid.UUID, subject string, groups []string, permission string) (bool, error) {
	actions, err := s.ResolveComponentActions(componentID, subject, groups)
	if err != nil {
		return false, err
	}
	for _, a := range actions {
		if models.MatchAction(a, permission) {
			return true, nil
		}
	}
	return false, nil
}

// HasPlatformPermission checks a platform-level §7 action (page/console
// visibility, org/user management) for a subject, scoped to an org. The
// subject is the Keycloak `sub`; orgID == nil means "global bindings only".
func (s *BindingService) HasPlatformPermission(orgID *uuid.UUID, subject string, groups []string, permission string) (bool, error) {
	bindings, err := s.platformBindRepo.ListMatching(orgID, subject, groups)
	if err != nil {
		return false, err
	}
	// Batched role + mapping lookup (#88): two queries total, then an in-memory
	// scan over the bindings.
	roleIDs := make([]uuid.UUID, 0, len(bindings))
	for _, b := range bindings {
		roleIDs = append(roleIDs, b.PlatformRoleID)
	}
	roles, _ := s.platformRoleRepo.ListByIDs(roleIDs)
	mapped, _ := s.roleActions.ActionsForRoles("platform", roleIDs)
	for _, b := range bindings {
		if pr, ok := roles[b.PlatformRoleID]; ok {
			for _, a := range unmarshalActions(pr.Actions) {
				if models.MatchAction(a, permission) {
					return true, nil
				}
			}
		}
		for _, a := range mapped[b.PlatformRoleID] {
			if models.MatchAction(a, permission) {
				return true, nil
			}
		}
	}
	return false, nil
}
