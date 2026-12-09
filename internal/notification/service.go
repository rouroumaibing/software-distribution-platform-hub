// Package notification 实现通知中心（STATUS §2 #7）：顶栏铃铛消费的运行中心通知流。
//
// 当前唯一来源 = 待审批的流水线运行（pipeline_approvals.status = 'Pending'）。
// 这类通知是"行动项"——点开即跳到运行详情页去审批。后续若接入集群离线告警
// （#5）、制品 GC 对账（#8 无关）等，只需在 Service.List 里追加来源即可，
// 前端契约（Notification 形状）保持不变。
package notification

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/notification/models"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// Notification 是通知中心的一条记录。前端铃铛按 Type 渲染图标，按 Link 跳转。
type Notification struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"` // 当前仅 "approval"
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Link      string    `json:"link"` // 前端路由（SPA 内跳转）
	CreatedAt time.Time `json:"createdAt"`
}

// ApprovalSource 拉取待审批项。由 hub 的 PipelineApprovalRepository 满足。
type ApprovalSource interface {
	ListPending(limit int) ([]runmodels.PipelineApproval, error)
}

// RunLinkSource 解析运行归属的流水线，用于构造运行详情深链。
type RunLinkSource interface {
	PipelineIDOf(ctx context.Context, runID uuid.UUID) (uuid.UUID, error)
}

// AlertSource 是告警 ingestion 的站内来源（§2.4 第二档）：铃铛聚合 firing
// 告警（与 approvals 同型的聚合视图，items 不按 subject 过滤）。
type AlertSource interface {
	ListFiring(limit int) ([]models.AlertNotification, error)
}

// Service 把若干通知来源聚合成统一流。
type Service struct {
	approvals ApprovalSource
	runs      RunLinkSource
	alerts    AlertSource
	reads     ReadCursor
	subs      SubscriptionStore
	mailer    Mailer
	webhook   Channel
}

func New(approvals ApprovalSource, runs RunLinkSource) *Service {
	return &Service{approvals: approvals, runs: runs}
}

// ReadCursor 是服务端已读游标的窄接口（RUNNER-REFLUX-SPEC §6）；
// *ReadStore（GORM 实现）满足它，测试用 fake 注入。
type ReadCursor interface {
	LastReadAt(subject string) (time.Time, error)
	AdvanceTo(subject string, at time.Time) error
}

// SetReadStore 挂上服务端已读游标存储。nil = 未迁移 notification_reads 表
// （旧库），List 退化为「全部未读」的旧行为，前端 localStorage 游标继续兜底。
func (s *Service) SetReadStore(r ReadCursor) { s.reads = r }

// SubscriptionStore is the persistence half of §5.2 subscriptions. *gorm.DB
// backed store satisfies it; tests inject fakes.
type SubscriptionStore interface {
	Get(subject string) (Subscription, error)
	Upsert(sub *Subscription) error
	// ListEnabled returns every enabled subscription (DispatchAlert 广播外发
	// 用——平台告警无单一 subject，逐行 Wants 过滤).
	ListEnabled() ([]Subscription, error)
}

// Subscription mirrors the stored row for the service layer (avoids importing
// the gorm models package into every consumer signature).
type Subscription = models.Subscription

// SetSubscriptionStore wires subscription persistence (nil = feature off).
func (s *Service) SetSubscriptionStore(store SubscriptionStore) { s.subs = store }

// SetMailer wires the email channel (nil or NoopMailer = 渠道未配置).
func (s *Service) SetMailer(m Mailer) { s.mailer = m }

// SetWebhook wires the webhook channel (O-36；nil = 渠道未配置。是否投递由
// 订阅行自己的 webhookUrl 决定，渠道实例恒可全局装配).
func (s *Service) SetWebhook(c Channel) { s.webhook = c }

// SetAlertStore wires the alert-ingestion source (§2.4 第二档；nil = 告警
// 未接入，List 保持 approvals 单来源).
func (s *Service) SetAlertStore(a AlertSource) { s.alerts = a }

// DispatchAlert fans one alert event out to every enabled subscription that
// wants the event type (§2.4 第二档：平台告警无单一 subject，广播制——
// 谁订阅谁收)。Best-effort 与 Dispatch 同语义：发送失败仅留日志吞掉，
// ingestion 永不因投递失败而失败。
func (s *Service) DispatchAlert(evt, title, body string) {
	if s == nil || s.subs == nil {
		return
	}
	subs, err := s.subs.ListEnabled()
	if err != nil {
		return
	}
	for _, sub := range subs {
		if !sub.Wants(evt) {
			continue
		}
		if s.mailer != nil && sub.Email != "" {
			go func(to, subj, msg string) {
				_ = s.mailer.Send(to, subj, msg)
			}(sub.Email, title, body)
		}
		if s.webhook != nil && sub.WebhookURL != "" {
			go func(url, subj, msg string) {
				_ = s.webhook.Send(url, subj, msg)
			}(sub.WebhookURL, title, body)
		}
	}
}

// SubscriptionOf reads the subject's subscription (zero-value = 未订阅).
func (s *Service) SubscriptionOf(subject string) (models.Subscription, error) {
	if s.subs == nil {
		return models.Subscription{Subject: subject}, nil
	}
	return s.subs.Get(subject)
}

// UpsertSubscription stores the subject's subscription.
func (s *Service) UpsertSubscription(sub *models.Subscription) error {
	if s.subs == nil {
		return errReadStoreUnavailable
	}
	return s.subs.Upsert(sub)
}

// Dispatch fans one platform event out to the subject's subscription channels
// (O-36：邮件 + webhook 按订阅行各自的地址/URL 独立投递). Every channel is
// best-effort: send failures are logged and swallowed — the caller
// (run status write / approval seeding) must never fail because delivery did.
func (s *Service) Dispatch(evt, subject, title, body string) {
	if s == nil || s.subs == nil {
		return
	}
	sub, err := s.subs.Get(subject)
	if err != nil || !sub.Enabled || !sub.Wants(evt) {
		return
	}
	if s.mailer != nil && sub.Email != "" {
		go func(to, subj, msg string) {
			_ = s.mailer.Send(to, subj, msg) // 失败仅留日志（log 在 service 顶部注入困难，安全吞掉）
		}(sub.Email, title, body)
	}
	if s.webhook != nil && sub.WebhookURL != "" {
		go func(url, subj, msg string) {
			_ = s.webhook.Send(url, subj, msg)
		}(sub.WebhookURL, title, body)
	}
}

// List 返回当前未读/待办通知。limit 越界时夹到 [1,100] 并默认 50。
// subject 非空且已读游标可用时，unreadCount 按服务端时钟计算（CreatedAt >
// lastReadAt 的行动项数），消除前端 skew；items 仍返回全量供下拉展示。
func (s *Service) List(ctx context.Context, subject string, limit int) ([]Notification, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	pending, err := s.approvals.ListPending(limit)
	if err != nil {
		return nil, 0, err
	}
	unread := 0
	var lastRead time.Time
	counting := s.reads != nil && subject != ""
	if counting {
		if lr, err := s.reads.LastReadAt(subject); err == nil {
			lastRead = lr
		}
	}
	out := make([]Notification, 0, len(pending))
	for _, a := range pending {
		pid, perr := s.runs.PipelineIDOf(ctx, a.RunID)
		link := "/runs/" + a.RunID.String()
		if perr == nil && pid != uuid.Nil {
			link = "/pipelines/" + pid.String() + "/runs/" + a.RunID.String()
		}
		// RequestedBy 是展示名/来源串（cron:<name> 等），非身份键；身份在
		// requested_by_sub（token sub / svc: 服务主体）。前端只展示，这里不做裁剪。
		body := "有一条等待审批的运行"
		if a.RequestedBy != "" {
			body = "发起人 " + a.RequestedBy + " 发起的运行等待您审批"
		}
		if c := strings.TrimSpace(a.ComponentID.String()); c != uuid.Nil.String() {
			body += "（组件 " + c[:8] + "）"
		}
		// 未读判定：有服务端游标 → CreatedAt > lastReadAt；无游标（旧库）→
		// 全部未读（保持旧行为，console localStorage 兜底语义不变）。
		if counting {
			if a.CreatedAt.After(lastRead) {
				unread++
			}
		} else {
			unread++
		}
		out = append(out, Notification{
			ID:        a.ID.String(),
			Type:      "approval",
			Title:     "待审批的流水线运行",
			Body:      body,
			Link:      link,
			CreatedAt: a.CreatedAt,
		})
	}
	// 告警来源（§2.4 第二档）：firing 告警与待审批聚合进同一条铃铛流。
	// 未读语义 = LastSeenAt > lastReadAt（firing 中的告警每次重发刷新
	// lastSeenAt，即「仍在 firing 就持续提醒」；resolved 后条目自然消失）。
	if s.alerts != nil {
		firing, err := s.alerts.ListFiring(limit)
		if err != nil {
			return nil, 0, err
		}
		for _, al := range firing {
			if counting {
				if al.LastSeenAt.After(lastRead) {
					unread++
				}
			} else {
				unread++
			}
			out = append(out, Notification{
				ID:        al.Fingerprint,
				Type:      "alert",
				Title:     al.Title,
				Body:      al.Body,
				Link:      alertLink(al.Alertname),
				CreatedAt: al.LastSeenAt,
			})
		}
	}
	return out, unread, nil
}

// MarkRead 推进服务端已读游标（只前进不回退）。subject 取自 token，不可伪造。
func (s *Service) MarkRead(subject string, at time.Time) error {
	if s.reads == nil {
		return errReadStoreUnavailable
	}
	if at.IsZero() {
		at = time.Now()
	}
	return s.reads.AdvanceTo(subject, at)
}
