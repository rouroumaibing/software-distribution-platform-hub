package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	models "github.com/rouroumaibing/software-distribution-platform-hub/internal/platform/models"
)

// Agent-op upgrade approval timeout (B4 审批闸的滞留兜底窗口)：pending_approval
// 超过该窗口的 op 由 SweepApprovalTimeouts 自动 reject。窗口挡的是"审批停滞"
// 而非不可逆事故，因此读取侧 fail-open（读失败沿用默认值，扫描不停摆）。
const (
	// DefaultAgentOpApprovalTimeout is the window used when the setting is
	// unset or unreadable (原 wire.go 硬编码 24h 的配置面化).
	DefaultAgentOpApprovalTimeout = 24 * time.Hour
	// MinAgentOpApprovalTimeout bounds the window from below: below one sweep
	// tick the window is meaningless (审批还来不及被人看到就被扫掉).
	MinAgentOpApprovalTimeout = 60 * time.Second
	// MaxAgentOpApprovalTimeout bounds the window from above: 30 days.
	MaxAgentOpApprovalTimeout = 30 * 24 * time.Hour
)

// AgentOpApprovalTimeout is the JSON payload stored under
// models.SettingKeyAgentOpApprovalTimeout.
type AgentOpApprovalTimeout struct {
	TimeoutSeconds int `json:"timeoutSeconds"`
}

// NormalizeAgentOpApprovalTimeout clamps a seconds value into the valid
// bounds. Values outside [Min, Max] are clamped, not rejected — the sweep
// consumer prefers a usable window over a hard failure.
func NormalizeAgentOpApprovalTimeout(secs int) int {
	switch {
	case secs < int(MinAgentOpApprovalTimeout/time.Second):
		return int(MinAgentOpApprovalTimeout / time.Second)
	case secs > int(MaxAgentOpApprovalTimeout/time.Second):
		return int(MaxAgentOpApprovalTimeout / time.Second)
	default:
		return secs
	}
}

// LoadAgentOpApprovalTimeout reads the approval-timeout setting. Unset →
// default; corrupt JSON or a store failure → error with the default as the
// companion value, so the sweep caller can fail-open in one branch.
func LoadAgentOpApprovalTimeout(store SettingStore) (time.Duration, error) {
	raw, err := store.Get(models.SettingKeyAgentOpApprovalTimeout)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return DefaultAgentOpApprovalTimeout, nil
	}
	if err != nil {
		return DefaultAgentOpApprovalTimeout, err
	}
	var v AgentOpApprovalTimeout
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return DefaultAgentOpApprovalTimeout, fmt.Errorf("corrupt %s setting: %w",
			models.SettingKeyAgentOpApprovalTimeout, err)
	}
	return time.Duration(NormalizeAgentOpApprovalTimeout(v.TimeoutSeconds)) * time.Second, nil
}

// SaveAgentOpApprovalTimeout validates then stores the approval-timeout
// setting. Rejection (not clamping) at the API boundary: an out-of-bounds
// request is a caller mistake the UI should surface, not silently absorb.
func SaveAgentOpApprovalTimeout(store SettingStore, v AgentOpApprovalTimeout) error {
	if v.TimeoutSeconds < int(MinAgentOpApprovalTimeout/time.Second) ||
		v.TimeoutSeconds > int(MaxAgentOpApprovalTimeout/time.Second) {
		return fmt.Errorf("timeoutSeconds out of bounds [%d, %d]: %d",
			int(MinAgentOpApprovalTimeout/time.Second),
			int(MaxAgentOpApprovalTimeout/time.Second), v.TimeoutSeconds)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return store.Put(models.SettingKeyAgentOpApprovalTimeout, string(b))
}

// GetAgentOpApprovalTimeout godoc
//
//	@Summary	读取 agent-op 升级审批超时窗口
//	@Produce	json
//	@Success	200	{object}	common.Envelope{data=AgentOpApprovalTimeout}
//	@Router		/platform/settings/agent-op-approval-timeout [get]
func (h *Handler) GetAgentOpApprovalTimeout(c *gin.Context) {
	d, err := LoadAgentOpApprovalTimeout(h.store)
	if err != nil {
		// fail-open：读失败仍按默认档返回，前端可继续编辑（扫描侧同语义）。
		common.OK(c, AgentOpApprovalTimeout{TimeoutSeconds: int(d / time.Second)})
		return
	}
	common.OK(c, AgentOpApprovalTimeout{TimeoutSeconds: int(d / time.Second)})
}

// PutAgentOpApprovalTimeout godoc
//
//	@Summary	保存 agent-op 升级审批超时窗口（下个 sweep tick 生效，无需重启）
//	@Accept		json
//	@Produce	json
//	@Param		body	body	AgentOpApprovalTimeout	true	"秒数，界 [60, 2592000]"
//	@Success	200	{object}	common.Envelope{data=AgentOpApprovalTimeout}
//	@Router		/platform/settings/agent-op-approval-timeout [put]
func (h *Handler) PutAgentOpApprovalTimeout(c *gin.Context) {
	var v AgentOpApprovalTimeout
	if err := c.ShouldBindJSON(&v); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := SaveAgentOpApprovalTimeout(h.store, v); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	common.OK(c, v)
}
