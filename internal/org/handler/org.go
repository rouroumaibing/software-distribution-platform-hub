package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/service"
)

type OrgHandler struct{ svc *service.OrgService }

func NewOrgHandler(svc *service.OrgService) *OrgHandler { return &OrgHandler{svc: svc} }

// RegisterRoutes mounts the read + create/update surface on the versioned api
// group.
//
// 显式注册（不采用 common.RegisterCRUD）是因为 org 的**删除**要单独挂平台守卫
// ——RegisterCRUD 一次注册五个方法，无法只把 DELETE 分到另一个 group。
//
// GET /orgs 与 GET /orgs/:id 挂 ResolveOrgScope：普通用户只看到自己绑定的
// 组织，平台管理员（iam:user:manage）全量（shared/features/service-group.md §4.1）。
func (h *OrgHandler) RegisterRoutes(rg *gin.RouterGroup, scope gin.HandlerFunc) {
	rg.POST("/orgs", h.Create)
	rg.GET("/orgs", scope, h.List)
	rg.GET("/orgs/:id", scope, h.Get)
	rg.PUT("/orgs/:id", h.Update)
}

// RegisterAdminRoutes mounts org deletion on the admin group. Deleting
// an organisation is a platform-level, high-blast-radius action — the
// service layer does no permission check (org/service/org.go Delete: 鉴权
// 在路由层完成) — so it must not be reachable by every authenticated user. The group carries the platform guard —
// consistent with
// §11 步骤 4 的平台守卫收口（与 componentRoleHandler.RegisterAdminRoutes 同手法）。
func (h *OrgHandler) RegisterAdminRoutes(rg *gin.RouterGroup) {
	rg.DELETE("/orgs/:id", h.Delete)
}

// orgScope translates (all, ids, ok) into nil = all / non-nil = own orgs.
func orgScope(c *gin.Context) []uuid.UUID {
	if middleware.OrgScopeAll(c) {
		return nil
	}
	ids, ok := middleware.OrgScopeIDs(c)
	if !ok {
		return []uuid.UUID{}
	}
	return ids
}

func (h *OrgHandler) Create(c *gin.Context) {
	var in models.Org
	if err := c.ShouldBindJSON(&in); err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	if err := h.svc.Create(&in); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.EchoCreated(c, h.svc, &in)
}

func (h *OrgHandler) Get(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	item, err := h.svc.Get(id)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	if ids := orgScope(c); ids != nil {
		allowed := false
		for _, oid := range ids {
			if oid == id {
				allowed = true
				break
			}
		}
		if !allowed {
			// 404 rather than 403: do not leak that another org exists.
			common.AbortWithError(c, common.ErrNotFound)
			return
		}
	}
	common.OK(c, item)
}

func (h *OrgHandler) Update(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	var in models.Org
	if err := c.ShouldBindJSON(&in); err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	if err := h.svc.Update(id, &in); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.EchoUpdated(c, h.svc, id, &in)
}

func (h *OrgHandler) Delete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	if err := h.svc.Delete(id); err != nil {
		common.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *OrgHandler) List(c *gin.Context) {
	p := common.ParsePagination(c)
	items, total, err := h.svc.ListVisible(orgScope(c), p)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OKPaged(c, items, total, p)
}
