package notification

// §2.4 第二档告警 ingestion 单测：归一化、fingerprint 去重状态机、token 门、
// 站内 List 聚合、订阅广播外发。fake 注入（先例 = dispatch_test.go /
// service_test.go）。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/notification/models"
)

type fakeAlertStore struct {
	mu    sync.Mutex
	rows  map[string]models.AlertNotification
	newly map[string]bool // 最近一次 UpsertFiring 的 transition 记录
}

func newFakeAlertStore() *fakeAlertStore {
	return &fakeAlertStore{rows: map[string]models.AlertNotification{}, newly: map[string]bool{}}
}

func (f *fakeAlertStore) UpsertFiring(in models.AlertNotification) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prev, ok := f.rows[in.Fingerprint]
	transition := !ok || !prev.Firing()
	in.Status = "firing"
	f.rows[in.Fingerprint] = in
	f.newly[in.Fingerprint] = transition
	return transition, nil
}

func (f *fakeAlertStore) MarkResolved(fingerprint string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[fingerprint]
	if !ok {
		return nil // 未知 fingerprint no-op（与 Gorm 实现同语义）
	}
	if row.Firing() {
		row.Status = "resolved"
		row.ResolvedAt = &at
		f.rows[fingerprint] = row
	}
	return nil
}

func (f *fakeAlertStore) ListFiring(limit int) ([]models.AlertNotification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]models.AlertNotification, 0, len(f.rows))
	for _, r := range f.rows {
		if r.Firing() {
			out = append(out, r)
		}
	}
	return out, nil
}

func mkAlert(fp, alertname string) alertmanagerAlert {
	return alertmanagerAlert{
		Status:      "firing",
		Labels:      map[string]string{"alertname": alertname, "severity": "critical", "target": "node-a"},
		Annotations: map[string]string{"summary": "Runner 离线：" + alertname},
		Fingerprint: fp,
	}
}

func TestAlertIngest_TransitionsAndFanout(t *testing.T) {
	store := newFakeAlertStore()
	svc := New(nil, nil)
	subs := &fakeSubStore{}
	_ = subs.Upsert(&models.Subscription{Subject: "ops1", Email: "ops@x.y", Events: "alert_firing", Enabled: true})
	_ = subs.Upsert(&models.Subscription{Subject: "quiet", Email: "q@x.y", Events: "run_finished", Enabled: true})
	svc.SetSubscriptionStore(subs)
	mailer := &recordingMailer{}
	svc.SetMailer(mailer)
	ing := NewAlertIngester(store, svc)

	now := time.Now()
	res := ing.Ingest(alertmanagerPayload{Status: "firing", Alerts: []alertmanagerAlert{
		mkAlert("fp1", "RunnerOffline"),
		mkAlert("fp2", "PipelineFailBurst"),
	}}, now)
	require.Equal(t, 2, res.Received)
	require.Equal(t, 2, res.Transitions)
	var sent []string
	waitFor(t, func() bool {
		sent = mailer.snapshot()
		return len(sent) == 2
	})

	// repeatInterval 重发：同 fingerprint 重复 firing → 不翻状态、不再外发。
	res = ing.Ingest(alertmanagerPayload{Status: "firing", Alerts: []alertmanagerAlert{
		mkAlert("fp1", "RunnerOffline"),
	}}, now)
	require.Equal(t, 0, res.Transitions)
	require.Never(t, func() bool { return len(mailer.snapshot()) != 2 },
		50*time.Millisecond, 5*time.Millisecond, "重复 firing 不应再外发")

	// resolved → 铃铛条目翻状态消失；再次 firing = 重新触发，恢复外发。
	resolved := mkAlert("fp1", "RunnerOffline")
	resolved.Status = "resolved"
	ing.Ingest(alertmanagerPayload{Status: "resolved", Alerts: []alertmanagerAlert{resolved}}, now)
	res = ing.Ingest(alertmanagerPayload{Status: "firing", Alerts: []alertmanagerAlert{
		mkAlert("fp1", "RunnerOffline"),
	}}, now)
	require.Equal(t, 1, res.Transitions)
	waitFor(t, func() bool { return len(mailer.snapshot()) == 3 })
}

func TestAlertIngest_Normalization(t *testing.T) {
	store := newFakeAlertStore()
	svc := New(nil, nil)
	ing := NewAlertIngester(store, svc)

	now := time.Now()
	ing.Ingest(alertmanagerPayload{Alerts: []alertmanagerAlert{{
		Status:      "firing",
		Labels:      map[string]string{"alertname": "HubErrorSpike", "severity": ""},
		Annotations: map[string]string{"summary": "hub 5xx 高企"},
		Fingerprint: "fp-norm",
	}}}, now)

	row := store.rows["fp-norm"]
	require.Equal(t, "HubErrorSpike", row.Title)
	require.Equal(t, "hub 5xx 高企", row.Body)
	require.Equal(t, "warning", row.Severity) // 空 severity 兜底
	require.Equal(t, "firing", row.Status)

	// 无 fingerprint 的条目被跳过（不 panic、不计入 transition）。
	res := ing.Ingest(alertmanagerPayload{Alerts: []alertmanagerAlert{{
		Status: "firing", Labels: map[string]string{"alertname": "X"},
	}}}, now)
	require.Equal(t, 0, res.Transitions)
}

func TestAlertLink_Mapping(t *testing.T) {
	require.Equal(t, "/admin/targets", alertLink("RunnerOffline"))
	require.Equal(t, "/admin/targets", alertLink("TargetDown"))
	require.Equal(t, "/runs", alertLink("PipelineFailBurst"))
	require.Equal(t, "", alertLink("UnknownRule"))
}

func TestAlertWebhookHandler_TokenGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newFakeAlertStore()
	svc := New(nil, nil)
	h := NewAlertWebhookHandler(NewAlertIngester(store, svc), "s3cret")

	do := func(h *AlertWebhookHandler, hdr string) *httptest.ResponseRecorder {
		r := gin.New()
		h.RegisterRoutes(r.Group("/api/v1"))
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/alerts/webhook",
			strings.NewReader(`{"version":"4","status":"firing","alerts":[{"status":"firing","fingerprint":"fp-t","labels":{"alertname":"TargetDown"},"annotations":{"summary":"down"}}]}`))
		req.Header.Set("Content-Type", "application/json")
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		r.ServeHTTP(w, req)
		return w
	}

	require.Equal(t, http.StatusUnauthorized, do(h, "Bearer wrong").Code)
	require.Equal(t, http.StatusOK, do(h, "Bearer s3cret").Code)
	require.Equal(t, http.StatusOK, do(h, "Bearer s3cret").Code) // 重复 firing 幂等 200

	// token 未配置 = 放行（装配侧已启动告警）。
	open := NewAlertWebhookHandler(NewAlertIngester(store, svc), "")
	require.Equal(t, http.StatusOK, do(open, "").Code)
}

func TestAlertWebhookHandler_BadPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewAlertWebhookHandler(NewAlertIngester(newFakeAlertStore(), New(nil, nil)), "")
	r := gin.New()
	h.RegisterRoutes(r.Group("/api/v1"))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/alerts/webhook", strings.NewReader(`{not-json`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestServiceList_AlertsMerged(t *testing.T) {
	store := newFakeAlertStore()
	_, _ = store.UpsertFiring(models.AlertNotification{
		Fingerprint: "fp-l1", Alertname: "RunnerOffline", Title: "RunnerOffline",
		Body: "node-a WS 断开", Status: "firing",
		FirstSeenAt: time.Now().Add(-time.Hour), LastSeenAt: time.Now(),
	})
	_, _ = store.UpsertFiring(models.AlertNotification{
		Fingerprint: "fp-l2", Alertname: "TargetDown", Title: "TargetDown", Status: "firing",
	})
	_ = store.MarkResolved("fp-l2", time.Now())

	svc := New(&fakeApprovals{}, fakeRuns{})
	svc.SetAlertStore(store)
	cursor := &fakeCursor{lastRead: time.Now().Add(-30 * time.Minute)}
	svc.SetReadStore(cursor)

	items, unread, err := svc.List(context.Background(), "sub-1", 50)
	require.NoError(t, err)
	require.Len(t, items, 1) // fp-l2 已 resolved 不入铃铛
	require.Equal(t, "alert", items[0].Type)
	require.Equal(t, "/admin/targets", items[0].Link)
	require.Equal(t, 1, unread) // fp-l1 LastSeenAt(now) 晚于游标(30m 前) 计未读
}
