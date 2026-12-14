package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

// 轮询式 SSE（与 run_stream.go 同款形态，PERFORMANCE-100X P-1）：
// 首连推送当前快照（回放，保证中途接入不丢上下文）→ 定时拉取 → 整包
// JSON 比对有变化才推 → run 终态 / 行消失后发 end 关闭。断线由消费端
// 自动重连（回放保证不丢状态）；消费端保留轮询兜底。
//
// 为什么不用事件总线：progress / 灰度快照的变更源是 runner 的
// MessageStatusUpdate 回写（ApplyStatus），hub 内没有现成的 per-run
// 变更广播；轮询式 SSE 用轻量只读查询换实时性，与日志流的既有形态
// 一致，不引入新的分发基础设施。

// StreamProgress is GET /runs/:id/progress/stream — progress SSE.
// Payload 与 GET /runs/:id/progress 同形：{phase, message, tasks[]}。
func (h *PipelineRunHandler) StreamProgress(c *gin.Context) {
	runID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if !beginSSE(c) {
		common.Fail(c, http.StatusInternalServerError, errStreamingUnsupported)
		return
	}
	write := newSSEWriter(c)

	current := func() (string, bool) { // (payload JSON, terminal)
		run, tasks, err := h.svc.Progress(runID)
		if err != nil {
			return "", true // run 不存在：推 end 结束，不挂轮询
		}
		raw, merr := json.Marshal(gin.H{"phase": run.Phase, "message": run.Message, "tasks": tasks})
		if merr != nil {
			return "", true
		}
		return string(raw), isTerminalRunPhase(string(run.Phase))
	}

	first, terminal := current()
	if first == "" {
		write("end", gin.H{"reason": "gone"})
		return
	}
	if !write("progress", json.RawMessage(first)) {
		return
	}
	if terminal {
		write("end", gin.H{"reason": "terminal"})
		return
	}

	last := first
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case <-ticker.C:
			payload, term := current()
			if payload == "" {
				write("end", gin.H{"reason": "gone"})
				return
			}
			if payload != last {
				last = payload
				if !write("progress", json.RawMessage(payload)) {
					return
				}
			}
			if term {
				write("end", gin.H{"reason": "terminal"})
				return
			}
		}
	}
}

// StreamSnapshots is GET /releases/snapshot/stream?pipelineRunId=… — rollout
// snapshot SSE for the release view. Payload 与 GET /releases 行集同形。
func (h *ReleaseHandler) StreamSnapshots(c *gin.Context) {
	var prID *uuid.UUID
	if v := c.Query("pipelineRunId"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, err)
			return
		}
		prID = &id
	}
	if !beginSSE(c) {
		common.Fail(c, http.StatusInternalServerError, errStreamingUnsupported)
		return
	}
	write := newSSEWriter(c)

	// 与 List 同语义的固定窗口：发布视图只消费 pipelineRunId 维度的快照行，
	// org 可见域与 List 相同（OrgScope 未挂载 = fail closed 空可见域）。
	var orgIDs []uuid.UUID
	if !middleware.OrgScopeAll(c) {
		ids, ok := middleware.OrgScopeIDs(c)
		if !ok {
			ids = []uuid.UUID{}
		}
		orgIDs = ids
	}
	paging := common.Pagination{Page: 1, PageSize: 50}
	current := func() string {
		items, _, err := h.svc.List(paging, prID, "", orgIDs)
		if err != nil {
			return "" // 查询失败：跳过本拍，流保持
		}
		raw, merr := json.Marshal(items)
		if merr != nil {
			return ""
		}
		return string(raw)
	}

	first := current()
	if first != "" && !write("snapshots", json.RawMessage(first)) {
		return
	}
	last := first
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case <-ticker.C:
			payload := current()
			if payload == "" {
				continue
			}
			if payload != last {
				last = payload
				if !write("snapshots", json.RawMessage(payload)) {
					return
				}
			}
		}
	}
}
