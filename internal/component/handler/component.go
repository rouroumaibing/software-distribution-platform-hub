package handler

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

// ServiceOrgResolver resolves a service to its org; the handler uses it to
// scope GET /services/:id/components for non-admin callers.
type ServiceOrgResolver interface {
	OrgOfService(serviceID uuid.UUID) (uuid.UUID, error)
}

type ComponentHandler struct {
	svc    *service.ComponentService
	svcOrg ServiceOrgResolver
}

func NewComponentHandler(svc *service.ComponentService, svcOrg ServiceOrgResolver) *ComponentHandler {
	return &ComponentHandler{svc: svc, svcOrg: svcOrg}
}

func (h *ComponentHandler) RegisterRoutes(rg *gin.RouterGroup, scope gin.HandlerFunc) {
	// POST is registered manually (not via common.RegisterCRUD) so Create
	// can stamp the owner from the authenticated identity and trigger the
	// §7.4 owner→component-admin auto-binding. GET/PUT/DELETE mirror the
	// RegisterCRUD shape.
	rg.POST("/components", h.Create)
	rg.GET("/components/:id", h.Get)
	rg.PUT("/components/:id", h.Update)
	rg.DELETE("/components/:id", h.Delete)
	rg.GET("/services/:id/components", scope, h.ListByService)
}

// Create stamps the component owner from the authenticated user when the
// request body leaves it unset, then persists (which auto-binds the owner
// as component-admin — see service.ComponentService.Create).
func (h *ComponentHandler) Create(c *gin.Context) {
	var in models.Component
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	// §7.4: 未显式指定 owner 时，创建者即为 owner（默认审批人/管理员）。
	// owner 记的是 token `sub`（§5.3）—— D3 之后仓库里没有本地用户 id 可取。
	if in.OwnerSub == nil && in.OwnerGroup == nil {
		if sub, ok := middleware.CurrentSubject(c); ok {
			in.OwnerSub = &sub
		}
	}
	if err := h.svc.Create(&in); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.EchoCreated(c, h.svc, &in)
}

func (h *ComponentHandler) Get(c *gin.Context) {
	common.RespondOne(c, h.svc.Get, func(c *gin.Context, err error) {
		common.Fail(c, http.StatusNotFound, err)
	})
}

func (h *ComponentHandler) Update(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var in models.Component
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Update(id, &in); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.EchoUpdated(c, h.svc, id, &in)
}

func (h *ComponentHandler) Delete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Delete(id); err != nil {
		// 透传 service 层结构化 *common.APIError 的状态码（如「有活跃 run」→ 409），
		// 而非一律 500（与 pipeline 删除处理器一致）。用 errors.As 以穿透 wrap。
		var ae *common.APIError
		if errors.As(err, &ae) {
			common.Fail(c, ae.Code, err)
		} else {
			common.Fail(c, http.StatusInternalServerError, err)
		}
		return
	}
	c.Status(http.StatusNoContent)
}

// ServiceGroupOf handles GET /components/:id/service-group: the service
// group the component's shared variable groups belong to (component → service
// → group). The console calls this instead of asking the user to pick an org
// (shared/features/service-group.md §2.4).
func (h *ComponentHandler) ServiceGroupOf(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	groupID, err := h.svc.ServiceGroupIDOf(id)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, gin.H{"serviceGroupId": groupID})
}

func (h *ComponentHandler) ListByService(c *gin.Context) {
	serviceID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	// Visible-domain re-check (shared/features/service-group.md §4.1): a
	// non-admin caller may list components only under services in their own
	// orgs. Out of scope → empty page, never 403 (no existence leak).
	if ids := middleware.OrgScopeFilter(c); ids != nil && h.svcOrg != nil {
		orgID, err := h.svcOrg.OrgOfService(serviceID)
		if err != nil {
			common.Fail(c, http.StatusInternalServerError, err)
			return
		}
		allowed := false
		for _, id := range ids {
			if id == orgID {
				allowed = true
				break
			}
		}
		if !allowed {
			common.OKPaged(c, []models.Component{}, 0, common.ParsePagination(c))
			return
		}
	}
	p := common.ParsePagination(c)
	items, total, err := h.svc.ListByService(serviceID, p)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OKPaged(c, items, total, p)
}
