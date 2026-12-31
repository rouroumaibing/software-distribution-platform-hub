package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

// ServiceGroupHandler serves /service-groups (shared/features/service-group.md
// §3.1). Listing is scoped by ResolveOrgScope: orgIDs==nil is the platform
// admin view, a non-nil slice is the caller's own orgs, and a missing scope
// (middleware not mounted) is an empty set — fail closed.
type ServiceGroupHandler struct {
	svc      *service.GroupService
	catalog  *service.Catalog
	orgNames func(ids []uuid.UUID) (map[uuid.UUID]string, error)
}

func NewServiceGroupHandler(svc *service.GroupService, catalog *service.Catalog, orgNames func(ids []uuid.UUID) (map[uuid.UUID]string, error)) *ServiceGroupHandler {
	return &ServiceGroupHandler{svc: svc, catalog: catalog, orgNames: orgNames}
}

// RegisterRoutes mounts the group resource family. scope is the ResolveOrgScope
// middleware; it precedes every read so a non-admin caller sees only their
// own orgs. Writes are guarded by DomainWriteGuard's parent rule family
// (shared/features/service-group.md §5.3), not here.
func (h *ServiceGroupHandler) RegisterRoutes(rg *gin.RouterGroup, scope gin.HandlerFunc) {
	rg.GET("/service-groups", scope, h.List)
	rg.POST("/service-groups", h.Create)
	rg.GET("/service-groups/:id", scope, h.Get)
	rg.PUT("/service-groups/:id", h.Update)
	rg.DELETE("/service-groups/:id", h.Delete)
	rg.GET("/service-groups/:id/services", scope, h.listServices)
}

// listServices is GET /service-groups/:id/services (replaces the former
// /service-trees/:id/services). It reuses Catalog's group listing and applies
// the same org scope re-check as Get.
func (h *ServiceGroupHandler) listServices(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	group, err := h.svc.Get(id)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	if ids := middleware.OrgScopeFilter(c); ids != nil {
		allowed := false
		for _, oid := range ids {
			if oid == group.OrgID {
				allowed = true
				break
			}
		}
		if !allowed {
			common.Fail(c, http.StatusNotFound, errNotFound)
			return
		}
	}
	items, total, err := h.catalog.ListByServiceGroup(id, common.ParsePagination(c))
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OKPaged(c, items, total, common.ParsePagination(c))
}

func (h *ServiceGroupHandler) List(c *gin.Context) {
	var orgFilter *uuid.UUID
	if raw := c.Query("orgId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, err)
			return
		}
		orgFilter = &id
	}
	items, err := h.svc.List(middleware.OrgScopeFilter(c), orgFilter, h.orgNames)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, items)
}

func (h *ServiceGroupHandler) Get(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	item, err := h.svc.Get(id)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	// Scope re-check: a caller whose scope is not "all" may only read groups
	// in their own orgs. 404 (not 403) so existence is not leaked.
	if ids := middleware.OrgScopeFilter(c); ids != nil {
		allowed := false
		for _, oid := range ids {
			if oid == item.OrgID {
				allowed = true
				break
			}
		}
		if !allowed {
			common.Fail(c, http.StatusNotFound, errNotFound)
			return
		}
	}
	names, _ := h.orgNames([]uuid.UUID{item.OrgID})
	common.OK(c, service.ServiceGroupView{ServiceGroup: *item, OrgName: names[item.OrgID]})
}

var errNotFound = common.DomainError(common.KindCatalog, http.StatusNotFound, 5, "service group not found")

func (h *ServiceGroupHandler) Create(c *gin.Context) {
	var in service.CreateInput
	if err := c.ShouldBindJSON(&in); err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	row, err := h.svc.Create(&in)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.Created(c, row)
}

func (h *ServiceGroupHandler) Update(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var in service.UpdateInput
	if err := c.ShouldBindJSON(&in); err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	row, err := h.svc.Update(id, &in)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, row)
}

func (h *ServiceGroupHandler) Delete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Delete(id); err != nil {
		common.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
