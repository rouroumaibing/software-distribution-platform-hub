package handler

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/repository"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/session"
)

// KeycloakDirectoryHandler is the management-plane proxy in front of the
// Keycloak Admin REST API (D3 re-estimation, ui-05 §7.14 M1 / ui-09 N-34):
// the console gets a user/group directory for subject pickers and account
// administration without ever holding admin credentials itself. Mounted on
// the platform group (user:manage). The org carrier groups (/<slug>) are
// orgsvc-owned and read-only through this proxy — enforced here, not just in
// the UI.
//
// The interface mirrors the client's capability set so tests can stub it.
type KeycloakDirectory interface {
	ListUsers(ctx context.Context, search string, first, max int) ([]keycloak.User, error)
	CreateUser(ctx context.Context, in keycloak.NewUser) (string, error)
	UpdateUser(ctx context.Context, id string, in keycloak.UserPatch) error
	ResetPassword(ctx context.Context, id, password string, temporary bool) error
	ListGroups(ctx context.Context, search string) ([]keycloak.Group, error)
	CreateGroup(ctx context.Context, name string) (string, error)
	GetGroup(ctx context.Context, id string) (keycloak.Group, error)
	ListGroupMembers(ctx context.Context, groupID string, first, max int) ([]keycloak.User, error)
	AddGroupMember(ctx context.Context, groupID, userID string) error
	RemoveGroupMember(ctx context.Context, groupID, userID string) error
	CreateSubGroup(ctx context.Context, parentPath, name string) (string, error)
	DeleteGroup(ctx context.Context, id string) error
	DeleteUser(ctx context.Context, id string) error
}

// reservedAdminGroupName is the org admin subgroup name (ACCESS-CONTROL §5).
// It is created by org provisioning and must never be created, renamed, or
// deleted through the console proxy.
const reservedAdminGroupName = "admins"

// builtinAdminGroupPath is the top-level bootstrap admin group path. It mirrors
// service.builtinAdminGroup (kept unexported there) and is the subject of the
// seeded platform-admin binding; deleting it would orphan that identity.
const builtinAdminGroupPath = "/admin"

// SubjectBindingClearer is the narrow cascade capability the directory delete
// handlers need: drop every binding row for a principal. Users are cleared by
// `sub` (DeleteBySubject); groups by KC group id (DeleteBindingsByGroupKCID),
// the key the binding tables match on. Extracted as an interface so handler
// tests can inject fakes without a live DB.
type SubjectBindingClearer interface {
	DeleteBySubject(subjectType, subjectID string) (int64, error)
	DeleteBindingsByGroupKCID(ctx context.Context, kcGroupID string) (int64, error)
}

// SessionClearer is the cascade capability for active-session invalidation.
type SessionClearer interface {
	DeleteBySubject(ctx context.Context, subjectID string) error
}

// OrgMembershipClearer is the cascade capability for the hub-side org
// membership relations (org_members): deleting a principal must not leave its
// org relations orphaned (ACCESS-CONTROL §3, same stance as 坑2).
type OrgMembershipClearer interface {
	DeleteBySubjectID(subjectID string) (int64, error)
}

type KeycloakDirectoryHandler struct {
	kc KeycloakDirectory
	// cascade deps are optional: wired via WithCascade so the handler can run
	// in tests without them. When present, user/group deletes also
	// clear hub RoleBindings + active sessions (坑2, ACCESS-CONTROL §10).
	// Interface types (not concrete repositories) so tests inject fakes.
	platformBindingRepo  SubjectBindingClearer
	componentBindingRepo SubjectBindingClearer
	sessionRepo          SessionClearer
	orgMembers           OrgMembershipClearer
}

func NewKeycloakDirectoryHandler(kc KeycloakDirectory) *KeycloakDirectoryHandler {
	return &KeycloakDirectoryHandler{kc: kc}
}

// WithCascade wires the repositories needed for cascade-on-delete (坑2). Returns
// the receiver so it can be chained at construction time. Parameters keep the
// concrete repository types (callers unchanged); the concrete types satisfy the
// narrow cascade interfaces above.
func (h *KeycloakDirectoryHandler) WithCascade(
	platform *repository.PlatformRoleBindingRepository,
	component *repository.BindingRepository,
	sess *session.Repository,
	orgMembers OrgMembershipClearer,
) *KeycloakDirectoryHandler {
	h.platformBindingRepo = platform
	h.componentBindingRepo = component
	h.sessionRepo = sess
	h.orgMembers = orgMembers
	return h
}

// cascadeClearForSubject removes every hub binding + active session + org
// membership tied to a principal so deleting a Keycloak principal never
// leaves an orphan grant or org relation (坑2). subjectID is the principal's
// binding key: the `sub` for a user, the KC group id for a group — binding
// tables are id-keyed, so a group is never cleared by its display path.
// Org memberships are keyed on the group path (the seeded /admin membership
// and per-org carrier paths), hence the separate path pass for groups.
// Missing repos are skipped (unit-test wiring); real failures are NOT
// swallowed: each one is logged and returned so the caller can surface it —
// a silently failed clear leaves an orphan grant that a same-name group
// rebuild would revive, which is exactly the failure this must not hide.
func (h *KeycloakDirectoryHandler) cascadeClearForSubject(ctx context.Context, subjectType, subjectID string) []string {
	if subjectID == "" {
		return nil
	}
	var failures []string
	fail := func(step string, err error) {
		logger.Errorf("directory cascade: subject=%s/%s step=%s: %v", subjectType, subjectID, step, err)
		failures = append(failures, step+": "+err.Error())
	}
	if subjectType == "group" {
		if h.platformBindingRepo != nil {
			if _, err := h.platformBindingRepo.DeleteBindingsByGroupKCID(ctx, subjectID); err != nil {
				fail("platform-bindings", err)
			}
		}
		if h.componentBindingRepo != nil {
			if _, err := h.componentBindingRepo.DeleteBindingsByGroupKCID(ctx, subjectID); err != nil {
				fail("component-bindings", err)
			}
		}
	} else {
		if h.platformBindingRepo != nil {
			if _, err := h.platformBindingRepo.DeleteBySubject(subjectType, subjectID); err != nil {
				fail("platform-bindings", err)
			}
		}
		if h.componentBindingRepo != nil {
			if _, err := h.componentBindingRepo.DeleteBySubject(subjectType, subjectID); err != nil {
				fail("component-bindings", err)
			}
		}
	}
	if h.sessionRepo != nil {
		if err := h.sessionRepo.DeleteBySubject(ctx, subjectID); err != nil {
			fail("sessions", err)
		}
	}
	if h.orgMembers != nil {
		if _, err := h.orgMembers.DeleteBySubjectID(subjectID); err != nil {
			fail("org-members", err)
		}
	}
	return failures
}

// cascadeClearGroupMemberships removes the path-keyed org memberships of a
// deleted group. Kept separate from cascadeClearForSubject because the two
// key spaces differ: bindings key on the KC group id, org_members on the
// display path — never the other way round.
func (h *KeycloakDirectoryHandler) cascadeClearGroupMemberships(_ context.Context, groupPath string) []string {
	if groupPath == "" || h.orgMembers == nil {
		return nil
	}
	if _, err := h.orgMembers.DeleteBySubjectID(groupPath); err != nil {
		logger.Errorf("directory cascade: group=%s step=org-members: %v", groupPath, err)
		return []string{"org-members: " + err.Error()}
	}
	return nil
}

func (h *KeycloakDirectoryHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.GET("/keycloak/users", h.ListUsers)
	rg.POST("/keycloak/users", h.CreateUser)
	rg.PUT("/keycloak/users/:id", h.UpdateUser)
	rg.PUT("/keycloak/users/:id/password", h.ResetUserPassword)
	rg.DELETE("/keycloak/users/:id", h.DeleteOrgUser)
	rg.GET("/keycloak/groups", h.ListGroups)
	rg.POST("/keycloak/groups", h.CreateGroup)
	rg.GET("/keycloak/groups/:id", h.GetGroup)
	rg.DELETE("/keycloak/groups/:id", h.DeleteGroup)
	rg.GET("/keycloak/groups/:id/members", h.ListGroupMembers)
	rg.PUT("/keycloak/groups/:id/members/:userId", h.AddGroupMember)
	rg.DELETE("/keycloak/groups/:id/members/:userId", h.RemoveGroupMember)

	// Org-scoped user/group management (ACCESS-CONTROL §4 / §5). These run on
	// the same platform group, so they resolve to /api/v1/users and
	// /api/v1/organizations/... — the contract paths in ACCESS-CONTROL.
	rg.POST("/users", h.CreateOrgUser)
	rg.DELETE("/users/:id", h.DeleteOrgUser)
	rg.POST("/organizations/:org/groups", h.CreateOrgGroup)
	rg.POST("/organizations/:org/groups/:group/users/:userId", h.AddOrgGroupMember)
	rg.DELETE("/organizations/:org/groups/:group/users/:userId", h.RemoveOrgGroupMember)
	rg.DELETE("/organizations/:org/groups/:group", h.DeleteOrgGroup)
}

// failDirectory maps the client's sentinels onto the permission error family;
// anything else falls through to the shared mapper (500 for unknown errors).
func failDirectory(c *gin.Context, err error) {
	switch {
	case errors.Is(err, keycloak.ErrNotFound):
		common.Fail(c, http.StatusNotFound,
			common.DomainError(common.KindPermission, http.StatusNotFound, 30, "Directory Entity Not Found"))
	case errors.Is(err, keycloak.ErrConflict):
		common.Fail(c, http.StatusConflict,
			common.DomainError(common.KindPermission, http.StatusConflict, 31, "Directory Entity Already Exists"))
	default:
		failPermission(c, err)
	}
}

type createUserReq struct {
	Username        string `json:"username"`
	Email           string `json:"email"`
	InitialPassword string `json:"initialPassword"`
}

type createUserResp struct {
	ID                string   `json:"id"`
	Username          string   `json:"username"`
	Email             string   `json:"email,omitempty"`
	TemporaryPassword string   `json:"temporaryPassword,omitempty"`
	RequiredActions   []string `json:"requiredActions,omitempty"`
}

func (h *KeycloakDirectoryHandler) ListUsers(c *gin.Context) {
	first, _ := strconv.Atoi(c.DefaultQuery("first", "0"))
	max, _ := strconv.Atoi(c.DefaultQuery("max", "100"))
	users, err := h.kc.ListUsers(c.Request.Context(), c.Query("search"), first, max)
	if err != nil {
		failDirectory(c, err)
		return
	}
	common.OK(c, users)
}

// CreateUser provisions the account in Keycloak and returns the temporary
// password exactly once — the password lives only in Keycloak (hub keeps no
// user table, §2.2), so the UI must surface it for one-time handoff.
func (h *KeycloakDirectoryHandler) CreateUser(c *gin.Context) {
	var in createUserReq
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(in.Username) == "" {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("username is required"))
		return
	}
	tempPassword := in.InitialPassword
	if tempPassword == "" {
		tempPassword = GenerateTemporaryPassword()
	}
	if len(tempPassword) < 12 {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("initialPassword must be at least 12 characters"))
		return
	}
	id, err := h.kc.CreateUser(c.Request.Context(), keycloak.NewUser{
		Username:        strings.TrimSpace(in.Username),
		Email:           strings.TrimSpace(in.Email),
		Enabled:         true,
		RequiredActions: []string{"UPDATE_PASSWORD"},
		InitialPassword: tempPassword,
	})
	if err != nil {
		failDirectory(c, err)
		return
	}
	common.Created(c, createUserResp{
		ID:                id,
		Username:          strings.TrimSpace(in.Username),
		Email:             strings.TrimSpace(in.Email),
		TemporaryPassword: tempPassword,
		RequiredActions:   []string{"UPDATE_PASSWORD"},
	})
}

type updateUserReq struct {
	Enabled *bool   `json:"enabled"`
	Email   *string `json:"email"`
}

func (h *KeycloakDirectoryHandler) UpdateUser(c *gin.Context) {
	var in updateUserReq
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if in.Enabled == nil && in.Email == nil {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("nothing to update: provide enabled or email"))
		return
	}
	if err := h.kc.UpdateUser(c.Request.Context(), c.Param("id"), keycloak.UserPatch{Enabled: in.Enabled, Email: in.Email}); err != nil {
		failDirectory(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type resetPasswordReq struct {
	Password string `json:"password"`
}

type resetPasswordResp struct {
	Temporary bool   `json:"temporary"`
	Password  string `json:"password"`
}

func (h *KeycloakDirectoryHandler) ResetUserPassword(c *gin.Context) {
	var in resetPasswordReq
	_ = c.ShouldBindJSON(&in) // body optional
	password := in.Password
	if password == "" {
		password = GenerateTemporaryPassword()
	}
	if len(password) < 12 {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("password must be at least 12 characters"))
		return
	}
	if err := h.kc.ResetPassword(c.Request.Context(), c.Param("id"), password, true); err != nil {
		failDirectory(c, err)
		return
	}
	common.OK(c, resetPasswordResp{Temporary: true, Password: password})
}

func (h *KeycloakDirectoryHandler) ListGroups(c *gin.Context) {
	groups, err := h.kc.ListGroups(c.Request.Context(), c.Query("search"))
	if err != nil {
		failDirectory(c, err)
		return
	}
	common.OK(c, groups)
}

func (h *KeycloakDirectoryHandler) CreateGroup(c *gin.Context) {
	var in struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(in.Name)
	if err := validateRBACGroupName(name); err != nil {
		common.Fail(c, http.StatusForbidden, err)
		return
	}
	id, err := h.kc.CreateGroup(c.Request.Context(), name)
	if err != nil {
		failDirectory(c, err)
		return
	}
	common.Created(c, keycloak.Group{ID: id, Name: name, Path: "/" + name})
}

// validateRBACGroupName enforces the proxy's write boundary: org carrier
// groups (/org:<slug>) are provisioned by orgsvc and must never be created or
// renamed through the directory; nested groups are out of scope for the
// console and path separators are rejected for the same reason.
func validateRBACGroupName(name string) error {
	switch {
	case name == "":
		return common.DomainError(common.KindPermission, http.StatusBadRequest, 32, "group name is required")
	case strings.Contains(name, "/"):
		return common.DomainError(common.KindPermission, http.StatusForbidden, 33, "nested groups are not supported; name must not contain /")
	case name == "org" || strings.HasPrefix(name, "org:"):
		return common.DomainError(common.KindPermission, http.StatusForbidden, 34, "org carrier groups (org:*) are managed by the platform")
	}
	return nil
}

func (h *KeycloakDirectoryHandler) GetGroup(c *gin.Context) {
	g, err := h.kc.GetGroup(c.Request.Context(), c.Param("id"))
	if err != nil {
		failDirectory(c, err)
		return
	}
	common.OK(c, g)
}

func (h *KeycloakDirectoryHandler) ListGroupMembers(c *gin.Context) {
	first, _ := strconv.Atoi(c.DefaultQuery("first", "0"))
	max, _ := strconv.Atoi(c.DefaultQuery("max", "200"))
	users, err := h.kc.ListGroupMembers(c.Request.Context(), c.Param("id"), first, max)
	if err != nil {
		failDirectory(c, err)
		return
	}
	common.OK(c, users)
}

// assertMutableGroup resolves the group and rejects org carrier groups with
// 403 before any mutation reaches Keycloak. Returns the resolved group so
// callers that need its path for cascade (delete) avoid a second GetGroup.
func (h *KeycloakDirectoryHandler) assertMutableGroup(c *gin.Context) (keycloak.Group, bool) {
	g, err := h.kc.GetGroup(c.Request.Context(), c.Param("id"))
	if err != nil {
		failDirectory(c, err)
		return keycloak.Group{}, false
	}
	if strings.HasPrefix(g.Path, "/org:") {
		common.Fail(c, http.StatusForbidden, common.DomainError(common.KindPermission, http.StatusForbidden, 35,
			"Org carrier groups are managed by the platform and read-only through the directory"))
		return keycloak.Group{}, false
	}
	// 默认 admin 组（service.builtinAdminGroup = "/admin"，bootstrap admin 的
	// 主组）不可删：删掉会让 bootstrap 身份失去主组、平台绑定悬空。与 /org:
	// 载体组一样在 handler 挡在 KC 调用之前。
	if g.Path == builtinAdminGroupPath {
		// 文案需覆盖删除/加人/移出三种变更：该组由平台管理，任何成员变更都会
		// 动摇 bootstrap 身份锚点（token 的 /admin claim 与平台绑定悬挂）。
		common.Fail(c, http.StatusForbidden, common.DomainError(common.KindPermission, http.StatusForbidden, 38,
			"the default admin group is managed by the platform and cannot be modified"))
		return keycloak.Group{}, false
	}
	return g, true
}

// DeleteGroup removes a top-level directory group. Org carrier groups are
// rejected by assertMutableGroup (403) before the KC call. Cascade runs AFTER
// the KC delete succeeds — the other order would wipe grants for a group that
// then fails to delete (over-clearing). Fail direction is now a detectable
// residue: cascade errors are logged AND returned as response warnings
// (200 + {warnings} instead of 204) so a leftover grant that a same-name
// group rebuild could revive is never silent (坑2 修正).
func (h *KeycloakDirectoryHandler) DeleteGroup(c *gin.Context) {
	g, ok := h.assertMutableGroup(c)
	if !ok {
		return
	}
	if err := h.kc.DeleteGroup(c.Request.Context(), c.Param("id")); err != nil {
		failDirectory(c, err)
		return
	}
	// Bindings are id-keyed: the group's KC id clears every grant it held.
	// Org memberships are path-keyed (the seeded /admin membership, org
	// carrier paths), so the display path gets its own membership-only pass.
	// Both run after the KC delete succeeded (the other order would wipe
	// grants for a group that then fails to delete — over-clearing).
	failures := h.cascadeClearForSubject(c.Request.Context(), "group", g.ID)
	failures = append(failures, h.cascadeClearGroupMemberships(c.Request.Context(), g.Path)...)
	respondDeleteWithWarnings(c, failures)
}

// respondDeleteWithWarnings answers a completed delete: 204 when the hub-side
// cascade fully succeeded, else 200 with the failure list. Both are 2xx —
// the caller's success path is unchanged; the warnings make the residue
// actionable instead of invisible.
func respondDeleteWithWarnings(c *gin.Context, failures []string) {
	if len(failures) == 0 {
		c.Status(http.StatusNoContent)
		return
	}
	common.OK(c, gin.H{"warnings": failures})
}

func (h *KeycloakDirectoryHandler) AddGroupMember(c *gin.Context) {
	if _, ok := h.assertMutableGroup(c); !ok {
		return
	}
	if err := h.kc.AddGroupMember(c.Request.Context(), c.Param("id"), c.Param("userId")); err != nil {
		failDirectory(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *KeycloakDirectoryHandler) RemoveGroupMember(c *gin.Context) {
	if _, ok := h.assertMutableGroup(c); !ok {
		return
	}
	if err := h.kc.RemoveGroupMember(c.Request.Context(), c.Param("id"), c.Param("userId")); err != nil {
		failDirectory(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// tempPasswordAlphabet excludes visually ambiguous characters (0/O, 1/l/I)
// so a one-time handoff password survives transcription.
const tempPasswordAlphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// GenerateTemporaryPassword produces a 16-character password containing at
// least one lowercase, one uppercase and one digit character. It panics if
// the system CSPRNG fails: a broken entropy source invalidates the whole
// temporary-credential flow, and a degraded fallback would be worse.
func GenerateTemporaryPassword() string {
	n := big.NewInt(int64(len(tempPasswordAlphabet)))
	draw := func() int {
		i, err := rand.Int(rand.Reader, n)
		if err != nil {
			panic("keycloak directory: crypto/rand failed: " + err.Error())
		}
		return int(i.Int64())
	}
	pw := make([]byte, 16)
	// Guaranteed classes first (digit / lowercase / uppercase), then random
	// tail, then a Fisher-Yates pass so the fixed positions do not leak.
	// Alphabet layout: [0..23] lowercase, [24..47] uppercase, [48..55] digits.
	pw[0] = tempPasswordAlphabet[48] // '2' — digit
	pw[1] = tempPasswordAlphabet[0]  // 'a' — lowercase
	pw[2] = tempPasswordAlphabet[24] // 'A' — uppercase
	for i := 3; i < len(pw); i++ {
		pw[i] = tempPasswordAlphabet[draw()]
	}
	for i := len(pw) - 1; i > 0; i-- {
		j := draw() % (i + 1)
		pw[i], pw[j] = pw[j], pw[i]
	}
	return string(pw)
}

// PasswordClassSatisfied reports whether pw mixes lowercase, uppercase and
// digit characters — the contract GenerateTemporaryPassword must uphold.
func PasswordClassSatisfied(pw string) bool {
	var hasLower, hasUpper, hasDigit bool
	for i := 0; i < len(pw); i++ {
		switch {
		case pw[i] >= 'a' && pw[i] <= 'z':
			hasLower = true
		case pw[i] >= 'A' && pw[i] <= 'Z':
			hasUpper = true
		case pw[i] >= '0' && pw[i] <= '9':
			hasDigit = true
		}
	}
	return hasLower && hasUpper && hasDigit
}

// resolveOrgGroupID maps an org + group name to its Keycloak group id via the
// directory interface (ListGroups is available on the interface, so no concrete
// *Client dependency is needed here).
func (h *KeycloakDirectoryHandler) resolveOrgGroupID(ctx context.Context, org, name string) (string, error) {
	groups, err := h.kc.ListGroups(ctx, name)
	if err != nil {
		return "", err
	}
	want := "/" + org + "/" + name
	for _, g := range groups {
		if g.Path == want {
			return g.ID, nil
		}
	}
	return "", keycloak.ErrNotFound
}

// validateOrgSlug rejects org slugs that must never become a group path
// segment: path/wildcard metacharacters (they would craft nested or
// all-matching paths) and the reserved platform groups — the bootstrap admin
// group and the legacy org-carrier namespace (org:*). Everything else is
// resolved against the directory below.
func validateOrgSlug(org string) *common.APIError {
	switch {
	case org == "":
		return common.DomainError(common.KindPermission, http.StatusBadRequest, 39, "org is required")
	case strings.ContainsAny(org, "/*"):
		return common.DomainError(common.KindPermission, http.StatusBadRequest, 39, "org must not contain / or *")
	case org == "admin" || org == "org" || strings.HasPrefix(org, "org:"):
		return common.DomainError(common.KindPermission, http.StatusForbidden, 40,
			"the default admin group and org carrier groups are managed by the platform and are not org slugs")
	}
	return nil
}

// orgGroupExists reports whether a top-level group with the exact path
// "/<org>" exists in the directory: an org slug without a backing group is
// not a provisioned org, and placing users under a non-existent path would
// materialize an ad-hoc group outside any org registry.
func (h *KeycloakDirectoryHandler) orgGroupExists(ctx context.Context, org string) (bool, error) {
	groups, err := h.kc.ListGroups(ctx, org)
	if err != nil {
		return false, err
	}
	want := "/" + org
	for _, g := range groups {
		if g.Path == want {
			return true, nil
		}
	}
	return false, nil
}

// CreateOrgUser provisions a user directly into an org (and optionally a group)
// with one shot: user.Groups = ["/{org}", "/{org}/{group}"] (ACCESS-CONTROL §4).
// Keycloak's hierarchical groups establish both the org and group membership in
// a single write — no second AddGroupMember call needed. The org slug is a
// trust boundary: it is validated against the reserved platform groups and
// resolved to an existing top-level directory group before any user is
// written, so a crafted slug cannot land a new user in /admin or another
// privileged group.
func (h *KeycloakDirectoryHandler) CreateOrgUser(c *gin.Context) {
	org := strings.TrimSpace(c.Query("org"))
	group := strings.TrimSpace(c.Query("group"))
	if verr := validateOrgSlug(org); verr != nil {
		common.Fail(c, verr.Code, verr)
		return
	}
	if strings.ContainsAny(group, "/*") {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("group must not contain / or *"))
		return
	}
	exists, err := h.orgGroupExists(c.Request.Context(), org)
	if err != nil {
		failDirectory(c, err)
		return
	}
	if !exists {
		common.Fail(c, http.StatusNotFound, common.DomainError(common.KindPermission, http.StatusNotFound, 41,
			"org does not match any directory group; provision the org first"))
		return
	}
	var in createUserReq
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(in.Username) == "" {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("username is required"))
		return
	}
	tempPassword := in.InitialPassword
	if tempPassword == "" {
		tempPassword = GenerateTemporaryPassword()
	}
	if len(tempPassword) < 12 {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("initialPassword must be at least 12 characters"))
		return
	}
	groups := []string{"/" + org}
	if group != "" {
		groups = append(groups, "/"+org+"/"+group)
	}
	id, err := h.kc.CreateUser(c.Request.Context(), keycloak.NewUser{
		Username:        strings.TrimSpace(in.Username),
		Email:           strings.TrimSpace(in.Email),
		Enabled:         true,
		RequiredActions: []string{"UPDATE_PASSWORD"},
		InitialPassword: tempPassword,
		Groups:          groups,
	})
	if err != nil {
		failDirectory(c, err)
		return
	}
	common.Created(c, createUserResp{
		ID:                id,
		Username:          strings.TrimSpace(in.Username),
		Email:             strings.TrimSpace(in.Email),
		TemporaryPassword: tempPassword,
		RequiredActions:   []string{"UPDATE_PASSWORD"},
	})
}

// DeleteOrgUser removes a Keycloak user and cascades: every hub RoleBinding
// (platform + component) and active session keyed on the user's `sub` (= KC
// user id) is cleared AFTER the KC delete succeeds (坑2, ACCESS-CONTROL §10),
// so the other order's over-clearing (grants wiped for a user that then
// fails to delete) cannot happen. Cascade failures are logged and returned
// as response warnings — a leftover grant must never be silent.
func (h *KeycloakDirectoryHandler) DeleteOrgUser(c *gin.Context) {
	id := c.Param("id")
	if err := h.kc.DeleteUser(c.Request.Context(), id); err != nil {
		failDirectory(c, err)
		return
	}
	failures := h.cascadeClearForSubject(c.Request.Context(), "user", id)
	respondDeleteWithWarnings(c, failures)
}

// CreateOrgGroup creates a subgroup under /{org} (ACCESS-CONTROL §5). The
// reserved `admins` subgroup is platform-managed and cannot be created through
// the console.
func (h *KeycloakDirectoryHandler) CreateOrgGroup(c *gin.Context) {
	org := strings.TrimSpace(c.Param("org"))
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		var b struct {
			Name string `json:"name"`
		}
		_ = c.ShouldBindJSON(&b)
		name = strings.TrimSpace(b.Name)
	}
	if name == "" {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("group name is required"))
		return
	}
	if name == reservedAdminGroupName {
		common.Fail(c, http.StatusForbidden, common.DomainError(common.KindPermission, http.StatusForbidden, 36, "the admins subgroup is reserved and managed by the platform"))
		return
	}
	id, err := h.kc.CreateSubGroup(c.Request.Context(), "/"+org, name)
	if err != nil {
		failDirectory(c, err)
		return
	}
	common.Created(c, keycloak.Group{ID: id, Name: name, Path: "/" + org + "/" + name})
}

// AddOrgGroupMember adds a user to an org subgroup (resolved by org+group name).
func (h *KeycloakDirectoryHandler) AddOrgGroupMember(c *gin.Context) {
	org := c.Param("org")
	group := c.Param("group")
	userID := c.Param("userId")
	gid, err := h.resolveOrgGroupID(c.Request.Context(), org, group)
	if err != nil {
		failDirectory(c, err)
		return
	}
	if err := h.kc.AddGroupMember(c.Request.Context(), gid, userID); err != nil {
		failDirectory(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// RemoveOrgGroupMember removes a user from an org subgroup.
func (h *KeycloakDirectoryHandler) RemoveOrgGroupMember(c *gin.Context) {
	org := c.Param("org")
	group := c.Param("group")
	userID := c.Param("userId")
	gid, err := h.resolveOrgGroupID(c.Request.Context(), org, group)
	if err != nil {
		failDirectory(c, err)
		return
	}
	if err := h.kc.RemoveGroupMember(c.Request.Context(), gid, userID); err != nil {
		failDirectory(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// DeleteOrgGroup removes an org subgroup and cascades: hub RoleBindings +
// active sessions keyed on the group path are cleared first (坑2), and the
// reserved `admins` subgroup is protected (service-layer enforced, not just UI).
func (h *KeycloakDirectoryHandler) DeleteOrgGroup(c *gin.Context) {
	org := c.Param("org")
	group := c.Param("group")
	if group == reservedAdminGroupName {
		common.Fail(c, http.StatusForbidden, common.DomainError(common.KindPermission, http.StatusForbidden, 37, "the admins subgroup cannot be deleted"))
		return
	}
	gid, err := h.resolveOrgGroupID(c.Request.Context(), org, group)
	if err != nil {
		failDirectory(c, err)
		return
	}
	h.cascadeClearForSubject(c.Request.Context(), "group", "/"+org+"/"+group)
	if err := h.kc.DeleteGroup(c.Request.Context(), gid); err != nil {
		failDirectory(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
