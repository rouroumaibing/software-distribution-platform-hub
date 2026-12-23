package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/repository"
)

// UserInfoHandler serves GET /api/userinfo — the console's only auth-related
// call (ACCOUNT-PERMISSION-MODEL §8 #3). The frontend uses it purely to
// hide/grey out buttons and menus; it is NOT a security boundary. The response
// is the subject's identity (subject/username), the orgs it belongs to under
// the `/org:<slug>` carrier, and the platform roles it currently holds.
type UserInfoHandler struct {
	platformBindRepo *repository.PlatformRoleBindingRepository
	platformRoleRepo *repository.PlatformRoleRepository
}

func NewUserInfoHandler(
	bindRepo *repository.PlatformRoleBindingRepository,
	roleRepo *repository.PlatformRoleRepository,
) *UserInfoHandler {
	return &UserInfoHandler{platformBindRepo: bindRepo, platformRoleRepo: roleRepo}
}

func (h *UserInfoHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.GET("/userinfo", h.Get)
}

type userInfoResponse struct {
	Subject   string   `json:"subject"`
	Username  string   `json:"username,omitempty"`
	Groups    []string `json:"groups"`
	Orgs      []string `json:"orgs"`
	OrgAdmins []string `json:"orgAdmins"`
	Roles     []string `json:"roles"`
}

func (h *UserInfoHandler) Get(c *gin.Context) {
	subject, ok := middleware.CurrentSubject(c)
	if !ok {
		common.Fail(c, http.StatusUnauthorized, common.ErrUnauthorized)
		return
	}
	// Bindings are id-keyed: ListMatching keeps only the KC group ids and
	// matches subject_kc_id against them. CurrentGroups returns display paths
	// ("/admin"), which the id filter drops, so group grants never resolve;
	// the authorization view (AuthzGroups) carries the ids the rows key on.
	// The two views serve different consumers and must not be collapsed:
	// ids for binding lookup, paths for the display-facing response.
	bindings, err := h.platformBindRepo.ListMatching(nil, subject, middleware.AuthzGroups(c))
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	// One batched role lookup instead of a SELECT per binding (#88).
	roleIDs := make([]uuid.UUID, 0, len(bindings))
	for _, b := range bindings {
		roleIDs = append(roleIDs, b.PlatformRoleID)
	}
	roleByID, err := h.platformRoleRepo.ListByIDs(roleIDs)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	var roles []string
	seen := map[string]struct{}{}
	for _, b := range bindings {
		pr, ok := roleByID[b.PlatformRoleID]
		if !ok {
			continue
		}
		if _, dup := seen[pr.Name]; dup {
			continue
		}
		seen[pr.Name] = struct{}{}
		roles = append(roles, pr.Name)
	}

	// Orgs / orgAdmins come from the same context dimensions the ownership
	// chain consumes — the hub-side org_members relation table when wired,
	// the token-groups fallback otherwise. Never re-parsed here.
	common.OK(c, userInfoResponse{
		Subject:   subject,
		Username:  middleware.CurrentPreferredUsername(c),
		Groups:    middleware.CurrentGroups(c),
		Orgs:      middleware.CurrentOrgs(c),
		OrgAdmins: middleware.CurrentOrgAdmins(c),
		Roles:     roles,
	})
}
