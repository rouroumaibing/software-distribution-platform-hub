package notification

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// Stream is GET /notifications/stream — 通知 SSE（PERFORMANCE-100X P-1）。
// 形态与 run 包的轮询式 SSE 一致：首连回放当前通知流快照 → 每 3s 拉取 →
// 整包 JSON 比对有变化才推 → 无终态（通知流常驻），连接断开即结束，
// 消费端保留 30s 轮询兜底。payload 与 GET /notifications 同形
// （{data, total, unreadCount}），消费端可无缝切换。
func (h *Handler) Stream(c *gin.Context) {
	subject := subjectOf(c)
	if subject == "" {
		common.Fail(c, http.StatusUnauthorized, errors.New("subject required"))
		return
	}
	if _, ok := c.Writer.(interface{ Flush() }); !ok {
		common.Fail(c, http.StatusInternalServerError, errors.New("streaming unsupported by response writer"))
		return
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	flusher := c.Writer.(interface{ Flush() })

	write := func(event string, payload any) bool {
		raw, err := json.Marshal(payload)
		if err != nil {
			return true // 丢事件保活
		}
		if _, err := c.Writer.WriteString("event: " + event + "\ndata: " + string(raw) + "\n\n"); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	current := func() string {
		items, unread, err := h.svc.List(c.Request.Context(), subject, 50)
		if err != nil {
			return "" // 查询失败：跳过本拍，流保持
		}
		raw, merr := json.Marshal(gin.H{"data": items, "total": len(items), "unreadCount": unread})
		if merr != nil {
			return ""
		}
		return string(raw)
	}

	first := current()
	if first != "" && !write("notifications", json.RawMessage(first)) {
		return
	}
	last := first
	ticker := time.NewTicker(3 * time.Second)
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
				if !write("notifications", json.RawMessage(payload)) {
					return
				}
			}
		}
	}
}
