package notification

// Alertmanager webhook ingestion（alerting-rules-design §2.4 第二档收口）。
//
// 链路：Alertmanager（AlertmanagerConfig CR，receiver=hub 公网端点）→ POST
// /api/v1/alerts/webhook → 归一化落 alert_notifications（fingerprint 去重）
// → ① 站内：Service.List 追加 AlertSource（铃铛契约不变，前端通用渲染）；
// ② 外发：仅 firing 状态翻转时对订阅 alert_firing 的主体做 email/webhook
// fan-out（DispatchAlert，best-effort）。
//
// 端点免 JWT——Alertmanager 无法携带用户会话，挂 pre-auth 组（先例 =
// auth_setup.go 的 /api/v1/auth）。防护三件：结构化 JSON 校验、1MB body
// 上限、可选共享 token（HUB_ALERT_WEBHOOK_TOKEN，空 = 不校验但启动告警）。

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/notification/models"
)

// AlertStore is the persistence half of ingestion; *GormAlertStore satisfies
// it, tests inject fakes.
type AlertStore interface {
	UpsertFiring(in models.AlertNotification) (bool, error)
	MarkResolved(fingerprint string, at time.Time) error
	ListFiring(limit int) ([]models.AlertNotification, error)
}

// alertmanagerAlert mirrors the Alertmanager webhook item (docs.aws / prometheus
// alertmanager notification format). Only the fields we consume are declared.
type alertmanagerAlert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
	Fingerprint string            `json:"fingerprint"`
}

type alertmanagerPayload struct {
	Version string              `json:"version"`
	Status  string              `json:"status"`
	Alerts  []alertmanagerAlert `json:"alerts"`
}

// IngestResult summarizes one webhook call for the response envelope.
type IngestResult struct {
	Received    int `json:"received"`    // payload 内告警条数
	Transitions int `json:"transitions"` // firing 状态翻转数（外发次数）
	Resolved    int `json:"resolved"`    // resolved 处理数
}

// AlertIngester normalizes Alertmanager alerts into alert_notifications and
// fans out subscriptions on firing transitions.
type AlertIngester struct {
	store AlertStore
	svc   *Service
}

func NewAlertIngester(store AlertStore, svc *Service) *AlertIngester {
	return &AlertIngester{store: store, svc: svc}
}

// Ingest processes one payload; per-alert failures are skipped（单条坏数据不
// 阻断整批——Alertmanager 会按 repeatInterval 重投）.
func (ing *AlertIngester) Ingest(p alertmanagerPayload, now time.Time) IngestResult {
	res := IngestResult{Received: len(p.Alerts)}
	for _, a := range p.Alerts {
		if a.Status == "resolved" {
			if err := ing.store.MarkResolved(a.Fingerprint, now); err != nil {
				continue
			}
			res.Resolved++
			continue
		}
		row, err := normalizeAlert(a, now)
		if err != nil {
			continue
		}
		transition, err := ing.store.UpsertFiring(row)
		if err != nil || !transition {
			continue
		}
		res.Transitions++
		// 仅 firing 翻转外发（D 类假设 2：repeatInterval 重发不重发通知；
		// resolved 不外发——v1 决策，恢复语义靠铃铛条目消失表达）。
		ing.svc.DispatchAlert(evtAlertFiring, row.Title, row.Body)
	}
	return res
}

// evtAlertFiring is the subscription event type for platform alert fan-out.
const evtAlertFiring = "alert_firing"

// normalizeAlert maps an Alertmanager item onto the stored row. Fingerprint is
// mandatory (dedup key); annotation fields fall back through the common
// Prometheus conventions.
func normalizeAlert(a alertmanagerAlert, now time.Time) (models.AlertNotification, error) {
	fp := strings.TrimSpace(a.Fingerprint)
	if fp == "" {
		return models.AlertNotification{}, errors.New("fingerprint required")
	}
	name := strings.TrimSpace(a.Labels["alertname"])
	if name == "" {
		name = "未命名告警"
	}
	body := firstNonEmpty(
		a.Annotations["summary"],
		a.Annotations["description"],
		a.Annotations["message"],
	)
	sev := strings.TrimSpace(a.Labels["severity"])
	if sev == "" {
		sev = "warning"
	}
	labels, _ := json.Marshal(a.Labels)
	startsAt := a.StartsAt
	if startsAt.IsZero() {
		startsAt = now
	}
	return models.AlertNotification{
		Fingerprint: fp,
		Alertname:   name,
		Severity:    sev,
		Title:       name,
		Body:        body,
		Labels:      string(labels),
		FirstSeenAt: startsAt,
		LastSeenAt:  now,
	}, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// alertLink maps alert names onto SPA deep links（D 类假设 5）：runner 相关
// 告警去接入管理，其余运行类告警去运行中心；未知告警不跳转。
func alertLink(alertname string) string {
	switch alertname {
	case "RunnerOffline", "TargetDown", "RunnerFlapping":
		return "/admin/targets"
	case "HubErrorSpike", "PipelineFailBurst":
		return "/runs"
	}
	return ""
}

// AlertWebhookHandler exposes POST /api/v1/alerts/webhook (pre-auth group).
type AlertWebhookHandler struct {
	ingest *AlertIngester
	token  string
}

func NewAlertWebhookHandler(ingest *AlertIngester, token string) *AlertWebhookHandler {
	return &AlertWebhookHandler{ingest: ingest, token: token}
}

// RegisterRoutes mounts the ingestion endpoint on a pre-auth group（调用方
// 传 r.Group("/api/v1")，先例 = auth_setup.go）.
func (h *AlertWebhookHandler) RegisterRoutes(g *gin.RouterGroup) {
	g.POST("/alerts/webhook", h.Ingest)
}

// authorize checks the shared token：Authorization: Bearer 或 ?token=。
// #6 收口后 token 为空时路由整体不挂载（main.go fail-closed），handler 侧
// 空 token 放行分支只是防御性兜底，正常装配不可达。
func (h *AlertWebhookHandler) authorize(c *gin.Context) bool {
	if h.token == "" {
		return true
	}
	got := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
	if got == "" {
		got = c.Query("token")
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) == 1
}

// Ingest godoc
//
//	@Summary		Alertmanager 告警投递入口
//	@Description	接收 Alertmanager webhook JSON，fingerprint 去重落库；firing 状态翻转触发订阅外发（站内铃铛经 /notifications 聚合可见）。免 JWT，可选共享 token。
//	@Tags			notification
//	@Accept			json
//	@Produce		json
//	@Param			body	body	alertmanagerPayload	true	"Alertmanager webhook payload"
//	@Success		200	{object}	common.Envelope{data=IngestResult}
//	@Router			/alerts/webhook [post]
func (h *AlertWebhookHandler) Ingest(c *gin.Context) {
	if !h.authorize(c) {
		common.Fail(c, http.StatusUnauthorized, errors.New("invalid token"))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	var payload alertmanagerPayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	res := h.ingest.Ingest(payload, time.Now())
	common.OK(c, res)
}
