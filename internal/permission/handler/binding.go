package handler

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	componentrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
)

// BindingHandler has no Update — re-granting a different role is a
// delete-then-create, so the resource's identity (component+user) always
// maps to exactly one role at a time.
type BindingHandler struct {
	svc           *service.BindingService
	componentRepo *componentrepo.ComponentRepository
}

func NewBindingHandler(svc *service.BindingService, componentRepo *componentrepo.ComponentRepository) *BindingHandler {
	return &BindingHandler{svc: svc, componentRepo: componentRepo}
}

func (h *BindingHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.POST("/components/:id/role-bindings", h.Create)
	rg.GET("/components/:id/role-bindings", h.List)
	rg.DELETE("/role-bindings/:id", h.Delete)
}

// validateBindingInput enforces the §7 subject model on a client-supplied
// binding: the subject must be fully named (type ∈ {user, group} + non-empty
// id), the role must be present, and the grant must not be born expired. It
// runs BEFORE any persistence — a binding row is a permission source, so a
// half-named subject would be unmatchable at check time and an empty role
// would grant nothing while looking like a grant in the console.
func validateBindingInput(in *models.ComponentRoleBinding) error {
	switch in.SubjectType {
	case "user", "group":
	default:
		return common.DomainErrorWithReasons(common.KindPermission, http.StatusBadRequest, 1,
			"invalid subjectType", "subjectType 须为 user 或 group")
	}
	if in.SubjectID == "" {
		return common.DomainErrorWithReasons(common.KindPermission, http.StatusBadRequest, 2,
			"subjectId is required", "subjectId 不能为空")
	}
	if in.ComponentRoleID == nil || *in.ComponentRoleID == uuid.Nil {
		return common.DomainErrorWithReasons(common.KindPermission, http.StatusBadRequest, 3,
			"componentRoleId is required", "componentRoleId 不能为空")
	}
	if in.ExpiresAt != nil && in.ExpiresAt.Before(time.Now()) {
		return common.DomainErrorWithReasons(common.KindPermission, http.StatusBadRequest, 4,
			"expiresAt is in the past", "expiresAt 不能早于当前时间")
	}
	return nil
}

func (h *BindingHandler) Create(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var in models.ComponentRoleBinding
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := validateBindingInput(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	in.ComponentID = componentID
	// GrantedBy is the granting subject's `sub` (§5.3) — always resolved
	// server-side from the authenticated request. Client-supplied values are
	// ignored, never trusted: the grantor stamp is audit evidence.
	grantedBy, ok := middleware.CurrentSubject(c)
	if !ok {
		common.Fail(c, http.StatusUnauthorized, errors.New("no authenticated subject"))
		return
	}
	in.GrantedBy = &grantedBy
	// Denormalize OrgID for multi-org isolation (best-effort; the lookup is
	// by component_id regardless, so a miss only loses the isolation hint).
	if in.OrgID == nil {
		if orgID, gerr := h.componentRepo.GetOrgID(componentID); gerr == nil && orgID != uuid.Nil {
			in.OrgID = &orgID
		}
	}
	if err := h.svc.Create(c.Request.Context(), &in); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.Created(c, in)
}

func (h *BindingHandler) List(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	items, err := h.svc.ListByComponent(componentID)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, items)
}

func (h *BindingHandler) Delete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Delete(id); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	c.Status(http.StatusNoContent)
}
