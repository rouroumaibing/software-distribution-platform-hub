package platform

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// Handler exposes platform settings (ui-12 §5.1 变更窗口 / §6.3 平台设置).
// Routes live on the admin group — org:manage-level visibility.
type Handler struct {
	store SettingStore
	// execCapacityFallback is the deploy-time EXEC_CONCURRENCY; GET reports
	// it when no capacity has been saved so the console shows the limit that
	// is actually in force.
	execCapacityFallback int
}

func NewHandler(store SettingStore) *Handler { return &Handler{store: store} }

// SetExecCapacityFallback installs the deploy-time default for GET.
func (h *Handler) SetExecCapacityFallback(n int) { h.execCapacityFallback = n }

// GetChangeWindow godoc
//
//	@Summary	读取变更窗口配置（§5.1）
//	@Produce	json
//	@Success	200	{object}	common.Envelope{data=ChangeWindow}
//	@Router		/platform/settings/change-window [get]
func (h *Handler) GetChangeWindow(c *gin.Context) {
	cw, err := LoadChangeWindow(h.store)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, cw)
}

// PutChangeWindow godoc
//
//	@Summary	保存变更窗口配置（§5.1 特性开关 + 时段）
//	@Accept		json
//	@Produce	json
//	@Param		body	body	ChangeWindow	true	"enabled=false 时窗口字段仅存档"
//	@Success	200	{object}	common.Envelope{data=ChangeWindow}
//	@Router		/platform/settings/change-window [put]
func (h *Handler) PutChangeWindow(c *gin.Context) {
	var cw ChangeWindow
	if err := c.ShouldBindJSON(&cw); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := SaveChangeWindow(h.store, cw); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	common.OK(c, cw)
}

// GetExecCapacity godoc
//
//	@Summary	读取执行容量（底座集群同时运行的 exec Job 上限）
//	@Produce	json
//	@Success	200	{object}	common.Envelope{data=ExecCapacity}
//	@Router		/platform/settings/exec-capacity [get]
func (h *Handler) GetExecCapacity(c *gin.Context) {
	cap, found, err := LoadExecCapacity(h.store)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	if !found {
		cap = ExecCapacity{MaxConcurrentJobs: h.execCapacityFallback}
	}
	common.OK(c, cap)
}

// PutExecCapacity godoc
//
//	@Summary	保存执行容量（底座集群同时运行的 exec Job 上限；下调不终止在跑任务）
//	@Accept		json
//	@Produce	json
//	@Param		body	body	ExecCapacity	true	"maxConcurrentJobs 1–500"
//	@Success	200	{object}	common.Envelope{data=ExecCapacity}
//	@Router		/platform/settings/exec-capacity [put]
func (h *Handler) PutExecCapacity(c *gin.Context) {
	var cap ExecCapacity
	if err := c.ShouldBindJSON(&cap); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := SaveExecCapacity(h.store, cap); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	common.OK(c, cap)
}
