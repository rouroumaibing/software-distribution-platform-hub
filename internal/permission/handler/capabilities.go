package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
)

// CapabilitiesHandler answers "what can THIS subject do on THIS component" —
// the console's single degradation source for component-scoped UI (PLANS #30).
// It is a self-report for UX only (hide/grey entries); the enforcement wall
// stays the per-route RequirePermission middleware. Resolution reuses the
// exact same BindingService.ResolveComponentActions the enforcement checker
// goes through, so UI degradation and server 403 can never disagree.
type CapabilitiesHandler struct {
	svc *service.BindingService
}

func NewCapabilitiesHandler(svc *service.BindingService) *CapabilitiesHandler {
	return &CapabilitiesHandler{svc: svc}
}

// RegisterRoutes is intentionally not used: the route is wired in main.go on
// the scoped group behind RequirePermission(component:read), so a subject who
// cannot even read the component never reaches the self-report.

type capabilitiesResponse struct {
	Actions []string `json:"actions"`
}

func (h *CapabilitiesHandler) Get(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	subject, ok := middleware.CurrentSubject(c)
	if !ok {
		common.Fail(c, http.StatusUnauthorized, common.ErrUnauthorized)
		return
	}
	actions, err := h.svc.ResolveComponentActions(componentID, subject, middleware.CurrentGroups(c))
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, capabilitiesResponse{Actions: actions})
}
