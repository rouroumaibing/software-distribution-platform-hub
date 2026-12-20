package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

// ComponentConfigHandler is hand-written (not common.RegisterCRUD) because
// Upsert needs the caller's identity for the audit log, and there's no
// plain Update — a config key is always create-or-overwrite.
type ComponentConfigHandler struct {
	svc *service.ComponentConfigService
}

func NewComponentConfigHandler(svc *service.ComponentConfigService) *ComponentConfigHandler {
	return &ComponentConfigHandler{svc: svc}
}

// 路由不再由本 handler 自挂：configs 三个端点全部是组件作用域，统一由
// cmd/hub/main.go 挂在 scoped 组并包 ResourceComponent 权限门（读
// config:read、写 config:update）。

func (h *ComponentConfigHandler) List(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var envID *uuid.UUID
	if raw := c.Query("environmentId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, err)
			return
		}
		envID = &id
	}
	p := common.ParsePagination(c)
	items, total, err := h.svc.List(componentID, envID, p)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	// secret 行不回吐明文：列表响应统一掩码（哨兵值与审计历史一致）。
	// 编辑回传掩码由 service.Upsert 的 sentinel 语义解释为「保留原值」。
	// 注意 items 是值切片：必须按下标写回，range 值副本上的修改不会生效。
	for i := range items {
		if items[i].IsSecret {
			items[i].Value = service.SecretMaskValue
		}
	}
	common.OKPaged(c, items, total, p)
}

func (h *ComponentConfigHandler) Upsert(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var in models.ComponentConfig
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	in.ComponentID = componentID
	in.Key = c.Param("key")

	// changedBy 取 token `sub`（§5.3）—— D3 之后没有本地用户 id 可用。
	var changedBy *string
	if sub, ok := middleware.CurrentSubject(c); ok {
		changedBy = &sub
	}
	if err := h.svc.Upsert(&in, changedBy); err != nil {
		common.AbortWithError(c, err)
		return
	}
	// secret 行不回吐明文：与 List 的掩码规则一致（Upsert 的 sentinel 语义
	// 已在 service 层把掩码回传解析回原值，回显前须重新掩掉）。
	if in.IsSecret {
		in.Value = service.SecretMaskValue
	}
	common.OK(c, in)
}

func (h *ComponentConfigHandler) Delete(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	key := c.Param("key")
	// environmentId 匹配环境级覆盖行;不传则删除全局默认行(与 List 的语义一致)。
	var envID *uuid.UUID
	if raw := c.Query("environmentId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, err)
			return
		}
		envID = &id
	}
	cfg, err := h.svc.GetByKey(componentID, key, envID)
	if err != nil {
		common.Fail(c, http.StatusNotFound, err)
		return
	}
	var changedBy *string
	if sub, ok := middleware.CurrentSubject(c); ok {
		changedBy = &sub
	}
	if err := h.svc.Delete(cfg.ID, changedBy); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	c.Status(http.StatusNoContent)
}
