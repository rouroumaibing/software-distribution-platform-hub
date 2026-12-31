package handler

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

type CatalogHandler struct{ svc *service.Catalog }

func NewCatalogHandler(svc *service.Catalog) *CatalogHandler { return &CatalogHandler{svc: svc} }

// RegisterRoutes mounts the service family. scope is ResolveOrgScope; it
// precedes GET /services so a non-admin caller lists only their own orgs.
// Single-row reads keep the existing wiring (the resource guard on
// /services/:id is unchanged by this feature).
func (h *CatalogHandler) RegisterRoutes(rg *gin.RouterGroup, scope gin.HandlerFunc) {
	rg.GET("/services", scope, h.List)
	common.RegisterCRUD[models.Service](rg, "/services", h.svc, http.MethodPut)
	rg.PUT("/services/:id", h.Update)
	rg.GET("/orgs/:id/services", h.ListByOrg)
}

// Update is PUT /services/:id. The body is decoded twice — into a key set
// and into the model — so the service layer overwrites only the keys the
// caller actually sent; a partial PUT cannot blank the other columns.
func (h *CatalogHandler) Update(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	var in models.Service
	if err := json.Unmarshal(raw, &in); err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	if err := h.svc.Update(id, &in, present); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.EchoUpdated(c, h.svc, id, &in)
}

// List is GET /services under the caller's org scope (nil = all).
func (h *CatalogHandler) List(c *gin.Context) {
	p := common.ParsePagination(c)
	orgIDs := middleware.OrgScopeFilter(c)
	items, total, err := h.svc.ListVisible(orgIDs, p)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OKPaged(c, items, total, p)
}

// ListByOrg 处理 `GET /orgs/:id/services`（附 A N-9）：返回该组织下（跨服务群）的
// 服务，供服务树页懒加载使用。可见域与 Get 同口径：非管理员只能列自己组织。
func (h *CatalogHandler) ListByOrg(c *gin.Context) {
	orgID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if ids := middleware.OrgScopeFilter(c); ids != nil {
		allowed := false
		for _, id := range ids {
			if id == orgID {
				allowed = true
				break
			}
		}
		if !allowed {
			common.AbortWithError(c, common.ErrNotFound)
			return
		}
	}
	p := common.ParsePagination(c)
	items, total, err := h.svc.ListByOrg(orgID, p)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OKPaged(c, items, total, p)
}
