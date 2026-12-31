package handler

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
)

// ServiceRoleBindingHandler serves the two-level admin grants
// (shared/features/service-group.md §3.2). The write guard is **in the
// handler**, not the DomainWriteGuard rule table: "is this subject an admin
// of *this* resource" needs a DB lookup the (method, path) table cannot
// express. CanManage walks org admin → group admin → service admin; a false
// result is 403 unless the subject also holds the platform permission.
type ServiceRoleBindingHandler struct {
	svc       *service.ServiceBindingService
	pc        middleware.PlatformPermissionChecker
	orgAdmins func(c *gin.Context) ([]uuid.UUID, error)
}

func NewServiceRoleBindingHandler(
	svc *service.ServiceBindingService,
	pc middleware.PlatformPermissionChecker,
	orgAdmins func(c *gin.Context) ([]uuid.UUID, error),
) *ServiceRoleBindingHandler {
	return &ServiceRoleBindingHandler{svc: svc, pc: pc, orgAdmins: orgAdmins}
}

func (h *ServiceRoleBindingHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.GET("/service-groups/:id/role-bindings", h.listGroup)
	rg.POST("/service-groups/:id/role-bindings", h.createGroup)
	rg.GET("/services/:id/role-bindings", h.listService)
	rg.POST("/services/:id/role-bindings", h.createService)
	rg.DELETE("/service-role-bindings/:id", h.remove)
}

func (h *ServiceRoleBindingHandler) listGroup(c *gin.Context) { h.list(c, models.ServiceBindingGroup) }
func (h *ServiceRoleBindingHandler) listService(c *gin.Context) {
	h.list(c, models.ServiceBindingService)
}

func (h *ServiceRoleBindingHandler) list(c *gin.Context, resourceType string) {
	rows, err := h.svc.List(resourceType, c.Param("id"))
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, rows)
}

func (h *ServiceRoleBindingHandler) createGroup(c *gin.Context) {
	h.create(c, models.ServiceBindingGroup)
}
func (h *ServiceRoleBindingHandler) createService(c *gin.Context) {
	h.create(c, models.ServiceBindingService)
}

func (h *ServiceRoleBindingHandler) requireManage(c *gin.Context, resourceType string, resourceID uuid.UUID) bool {
	return RequireParentAdmin(c, h.svc, h.pc, h.orgAdmins, resourceType, resourceID)
}

const platformFallbackAction = "iam:user:manage"

// ParentAdminChecker is the CanManage half of ServiceBindingService; other
// handlers (variable groups) depend on this so they never import the whole
// permission service.
type ParentAdminChecker interface {
	CanManage(resourceType string, resourceID uuid.UUID, subject string, groups []string, orgAdminIDs []uuid.UUID) (bool, error)
}

// RequireParentAdmin is the handler-level guard for writes on a service group
// or service subtree resource. It resolves the caller's admin-org set from
// the request context (same source as the middleware), asks CanManage, then
// falls back to the platform permission. On rejection it has already written
// the response and aborted; the caller just returns.
func RequireParentAdmin(c *gin.Context, svc ParentAdminChecker, pc middleware.PlatformPermissionChecker, orgAdmins func(*gin.Context) ([]uuid.UUID, error), resourceType string, resourceID uuid.UUID) bool {
	subject, ok := middleware.CurrentSubject(c)
	if !ok {
		common.Fail(c, http.StatusUnauthorized, errors.New("no subject"))
		c.Abort()
		return false
	}
	orgAdminIDs, err := orgAdmins(c)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		c.Abort()
		return false
	}
	allowed, err := svc.CanManage(resourceType, resourceID, subject, middleware.AuthzGroups(c), orgAdminIDs)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		c.Abort()
		return false
	}
	if allowed {
		return true
	}
	pallowed, err := pc.HasPlatformPermission(nil, subject, middleware.AuthzGroups(c), platformFallbackAction)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		c.Abort()
		return false
	}
	if !pallowed {
		common.Fail(c, http.StatusForbidden, errors.New("forbidden: not an admin of this resource"))
		c.Abort()
		return false
	}
	return true
}

func (h *ServiceRoleBindingHandler) create(c *gin.Context, resourceType string) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	if !h.requireManage(c, resourceType, id) {
		return
	}
	var in service.ServiceBindingCreateInput
	if err := c.ShouldBindJSON(&in); err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	by := middleware.CurrentPreferredUsername(c)
	row, err := h.svc.Create(c.Request.Context(), resourceType, id, &in, by)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.Created(c, row)
}

// remove handles DELETE /service-role-bindings/:id: read the grant to learn
// its resource, then apply the same manage check on that resource.
func (h *ServiceRoleBindingHandler) remove(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	row, err := h.svc.Get(id)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	if !h.requireManage(c, row.ResourceType, row.ResourceID) {
		return
	}
	if err := h.svc.Delete(id); err != nil {
		common.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
