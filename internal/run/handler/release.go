package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/service"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// ReleaseHandler serves the /releases CRUD surface consumed by the console's
// release view. Releases are global (not component-scoped), so routes are
// registered on the versioned api group. Permission is left to the global
// auth middleware for now; release-level permission granularity is tracked
// under backlog P1-1 and will tighten this bare mount later.
type ReleaseHandler struct{ svc *service.ReleaseService }

func NewReleaseHandler(svc *service.ReleaseService) *ReleaseHandler {
	return &ReleaseHandler{svc: svc}
}

func (h *ReleaseHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.POST("/releases", h.Create)
	// GET /releases 与 /releases/snapshot/stream 由 RegisterListRoute 单独挂载：两者都
	// 依赖 ResolveOrgScope 先把可见域注入 ctx，否则 handler 读不到 OrgScopeIDs 会
	// fail-closed 成空集——admin 也看不到任何灰度行，发布页的「暂停」按钮因此永远禁用。
	rg.GET("/releases/:id", h.Get)
	rg.PUT("/releases/:id", h.Update)
	rg.DELETE("/releases/:id", h.Delete)
}

// RegisterListRoute mounts the two rollout read endpoints (list + SSE stream)
// with the org-visibility middleware in front. Kept separate from
// RegisterRoutes so the middleware dependency (binding checker + org alias
// resolver) stays in main.go where the other scoped list endpoints (/runs,
// /runs/facets) are wired the same way.
func (h *ReleaseHandler) RegisterListRoute(rg *gin.RouterGroup, orgScope gin.HandlerFunc) {
	rg.GET("/releases", orgScope, h.List)
	rg.GET("/releases/snapshot/stream", orgScope, h.StreamSnapshots)
}

// rolloutRunPatch is the PUT /releases/:id request body: a field-level
// whitelist (json tags over service.RolloutRunPatch). Binding the JSON
// straight onto models.RolloutRun let any key in the body overwrite any
// column — notably task_run_id, the key the runner's status sync upserts by,
// so a PUT could redirect a task's future rollout snapshots onto another row.
// The patch struct has no TaskRunID / ID field at all, so those keys are
// dropped by the binder rather than trusted.
type rolloutRunPatch struct {
	WorkloadRef      *string                 `json:"workloadRef"`
	Phase            *runnerapi.RolloutPhase `json:"phase"`
	CurrentStepIndex *int                    `json:"currentStepIndex"`
	CurrentWeight    *int                    `json:"currentWeight"`
	StepHistory      *json.RawMessage        `json:"stepHistory"`
	StartTime        *time.Time              `json:"startTime"`
	CompletionTime   *time.Time              `json:"completionTime"`
}

func (h *ReleaseHandler) Create(c *gin.Context) {
	var in models.RolloutRun
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Create(&in); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.EchoCreated(c, h.svc, &in)
}

func (h *ReleaseHandler) List(c *gin.Context) {
	p := common.ParsePagination(c)
	var prID *uuid.UUID
	if v := c.Query("pipelineRunId"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			prID = &id
		}
	}
	// scope: releases 是全局资源，仅 "global" 合法（缺省即 global）。
	if v := c.Query("scope"); v != "" && v != "global" {
		common.Fail(c, http.StatusBadRequest, fmt.Errorf("invalid scope %q: releases are global, only scope=global is supported", v))
		return
	}
	// state: 发布视图语义筛选（STATUS §2 #14）。
	state := c.Query("state")
	// 组织可见域：ResolveOrgScope 已把主体的可见 org 集合注入 ctx。平台
	// 管理员（OrgScopeAll）不过滤；普通用户只看自己可见 org 的发布；中间件
	// 未挂载（装配遗漏）= fail closed 空可见域。
	var orgIDs []uuid.UUID
	if !middleware.OrgScopeAll(c) {
		ids, ok := middleware.OrgScopeIDs(c)
		if !ok {
			ids = []uuid.UUID{}
		}
		orgIDs = ids
	}
	items, total, err := h.svc.List(p, prID, state, orgIDs)
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	common.OKPaged(c, items, total, p)
}

func (h *ReleaseHandler) Get(c *gin.Context) {
	common.RespondOne(c, h.svc.Get, func(c *gin.Context, err error) {
		common.Fail(c, http.StatusNotFound, err)
	})
}

func (h *ReleaseHandler) Update(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	// Bind into the whitelist DTO, never into the row model: keys outside the
	// patch (id, taskRunId, pipelineRunId, …) are ignored by the binder.
	var patch rolloutRunPatch
	if err := c.ShouldBindJSON(&patch); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	item, err := h.svc.ApplyPatch(id, &service.RolloutRunPatch{
		WorkloadRef:      patch.WorkloadRef,
		Phase:            patch.Phase,
		CurrentStepIndex: patch.CurrentStepIndex,
		CurrentWeight:    patch.CurrentWeight,
		StepHistory:      patch.StepHistory,
		StartTime:        patch.StartTime,
		CompletionTime:   patch.CompletionTime,
	})
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, item)
}

func (h *ReleaseHandler) Delete(c *gin.Context) {
	common.DeleteOne(c, h.svc.Delete, func(c *gin.Context, err error) {
		common.Fail(c, http.StatusInternalServerError, err)
	})
}
