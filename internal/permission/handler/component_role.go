package handler

import (
	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
)

// ComponentRoleHandler exposes the §7.3 component-scoped roles
// (component_roles) so the console can populate the role picker when granting
// a ComponentRoleBinding, and so a platform admin can define custom roles.
//
// Built-in roles are seeded (component-viewer / component-editor /
// component-approver / component-admin) and are immutable through this API;
// org-scoped custom roles (org_id != NULL) are created / edited / deleted here
// (B-11 自定义角色).
type ComponentRoleHandler struct{ svc *service.ComponentRoleService }

func NewComponentRoleHandler(svc *service.ComponentRoleService) *ComponentRoleHandler {
	return &ComponentRoleHandler{svc: svc}
}

// RegisterRoutes mounts the **read** surface. It stays on the bare `api`
// group on purpose: the console's PermissionsTab uses this list to populate the
// role picker for any component-scoped user, so requiring the platform-level
// `user:manage` action here would break ordinary component admins.
func (h *ComponentRoleHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.GET("/component-roles", h.List)
	rg.GET("/component-roles/:id", h.Get)
}

// RegisterAdminRoutes mounts the **write** surface (B-11 自定义角色).
//
// 定义角色是平台级动作 —— 与 `/platform-roles` 同级。所以它挂到
// `platformGroup`（要求平台级 `user:manage`），而不是跟 List 一起裸挂：
// 角色是权限的来源，能改角色就等于能给自己加权限，写端点不能只靠"登录了"。
func (h *ComponentRoleHandler) RegisterAdminRoutes(rg *gin.RouterGroup) {
	rg.POST("/component-roles", h.Create)
	rg.PUT("/component-roles/:id", h.Update)
	rg.DELETE("/component-roles/:id", h.Delete)
}

func (h *ComponentRoleHandler) List(c *gin.Context) {
	items, err := h.svc.List()
	if err != nil {
		failPermission(c, err)
		return
	}
	common.OK(c, items)
}

func (h *ComponentRoleHandler) Get(c *gin.Context) {
	respondOne(c, h.svc.Get, failPermission)
}

func (h *ComponentRoleHandler) Create(c *gin.Context) {
	createOne(c, h.svc.Create, failPermission)
}

func (h *ComponentRoleHandler) Update(c *gin.Context) {
	updateOne(c, h.svc.Update, h.svc.Get, failPermission)
}

func (h *ComponentRoleHandler) Delete(c *gin.Context) {
	deleteOne(c, h.svc.Delete, failPermission)
}
