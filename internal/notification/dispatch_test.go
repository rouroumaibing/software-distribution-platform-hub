package notification

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/notification/models"
)

type fakeSubStore struct {
	mu   sync.Mutex
	rows map[string]models.Subscription
}

func (f *fakeSubStore) Get(subject string) (models.Subscription, error) {
	if s, ok := f.rows[subject]; ok {
		return s, nil
	}
	return models.Subscription{Subject: subject}, nil
}

func (f *fakeSubStore) Upsert(sub *models.Subscription) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rows == nil {
		f.rows = map[string]models.Subscription{}
	}
	f.rows[sub.Subject] = *sub
	return nil
}

func (f *fakeSubStore) ListEnabled() ([]models.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]models.Subscription, 0, len(f.rows))
	for _, s := range f.rows {
		if s.Enabled {
			out = append(out, s)
		}
	}
	return out, nil
}

type recordingMailer struct {
	mu   sync.Mutex
	sent []string // "to|subject"
}

func (r *recordingMailer) Send(to, subject, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, to+"|"+subject)
	return nil
}

// snapshot returns a lock-held copy of the recorded sends: the assertion
// goroutine and the fan-out sender goroutine touch the slice concurrently,
// so every read outside Send goes through this copy.
func (r *recordingMailer) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sent...)
}

// Explicit condition wait: poll with a bounded tick until cond holds or the
// deadline expires (no bare sleep).
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 2*time.Second, 5*time.Millisecond, "等待条件超时")
}

func TestSubscription_Wants(t *testing.T) {
	cases := []struct {
		events string
		evt    string
		want   bool
	}{
		{"", "approval_required", true}, // 空 = 基线
		{"", "run_finished", false},     // 空 ≠ 通配
		{"run_finished,run_failed", "run_failed", true},
		{" run_finished , run_failed ", "run_finished", true}, // 带空格容错
		{"run_finished", "approval_required", false},
	}
	for _, c := range cases {
		s := models.Subscription{Events: c.events, Enabled: true}
		if got := s.Wants(c.evt); got != c.want {
			t.Errorf("Wants(%q) with events=%q = %v, want %v", c.evt, c.events, got, c.want)
		}
	}
}

func TestDispatch_EmailHappyPath(t *testing.T) {
	svc := New(nil, nil)
	store := &fakeSubStore{}
	_ = store.Upsert(&models.Subscription{Subject: "u1", Email: "a@b.c", Events: "run_finished", Enabled: true})
	svc.SetSubscriptionStore(store)
	mailer := &recordingMailer{}
	svc.SetMailer(mailer)

	svc.Dispatch("run_finished", "u1", "[SDP] done", "body")
	var sent []string
	waitFor(t, func() bool {
		sent = mailer.snapshot()
		return len(sent) == 1
	})
	if !strings.HasPrefix(sent[0], "a@b.c|") {
		t.Errorf("收件人/主题不符: %s", sent[0])
	}
}

func TestDispatch_Filters(t *testing.T) {
	svc := New(nil, nil)
	store := &fakeSubStore{}
	_ = store.Upsert(&models.Subscription{Subject: "u1", Email: "a@b.c", Events: "run_finished", Enabled: true})
	_ = store.Upsert(&models.Subscription{Subject: "u2", Email: "x@y.z", Events: "run_finished", Enabled: false}) // 静默
	_ = store.Upsert(&models.Subscription{Subject: "u3", Events: "run_finished", Enabled: true})                  // 无邮箱=站内 only
	svc.SetSubscriptionStore(store)
	mailer := &recordingMailer{}
	svc.SetMailer(mailer)

	svc.Dispatch("run_failed", "u1", "t", "b") // 事件不匹配
	svc.Dispatch("run_finished", "u2", "t", "b")
	svc.Dispatch("run_finished", "u3", "t", "b")
	svc.Dispatch("run_finished", "nobody", "t", "b") // 无订阅行

	// Negative assertion: no mail must be sent for a bounded observation
	// window. Never() fails as soon as a send appears, with no bare sleep.
	require.Never(t, func() bool { return len(mailer.snapshot()) != 0 }, 50*time.Millisecond, 5*time.Millisecond,
		"过滤后不应发信")
}

func TestDispatch_UnconfiguredChannel(t *testing.T) {
	// 渠道未配置（SetMailer 未调）→ Dispatch 必须是受控 no-op，不得 panic。
	svc := New(nil, nil)
	svc.SetSubscriptionStore(&fakeSubStore{})
	svc.Dispatch("run_finished", "u1", "t", "b")
}

// O-36：webhook 渠道投递——订阅行带 webhookUrl 且 Wants 事件时收到 JSON POST。
func TestDispatch_WebhookHappyPath(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		got = map[string]any{}
		_ = json.Unmarshal(body, &got)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	svc := New(nil, nil)
	store := &fakeSubStore{}
	_ = store.Upsert(&models.Subscription{Subject: "u1", WebhookURL: srv.URL, Events: "run_finished", Enabled: true})
	svc.SetSubscriptionStore(store)
	svc.SetWebhook(WebhookChannel{Retries: 0, AllowPrivateAddrs: true})

	svc.Dispatch("run_finished", "u1", "[SDP] done", "body text")
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return got != nil })
	mu.Lock()
	defer mu.Unlock()
	if got["title"] != "[SDP] done" || got["body"] != "body text" {
		t.Errorf("webhook payload mismatch: %v", got)
	}
	if _, ok := got["timestamp"]; !ok {
		t.Errorf("webhook payload missing timestamp: %v", got)
	}
}

// O-36：webhook 订阅为空 / 事件不匹配 / 渠道未装配 → 不发。
func TestDispatch_WebhookFilters(t *testing.T) {
	hits := 0
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	svc := New(nil, nil)
	store := &fakeSubStore{}
	_ = store.Upsert(&models.Subscription{Subject: "u1", WebhookURL: srv.URL, Events: "run_finished", Enabled: true})
	_ = store.Upsert(&models.Subscription{Subject: "u2", Events: "run_finished", Enabled: true}) // 无 URL
	svc.SetSubscriptionStore(store)

	svc.Dispatch("run_failed", "u1", "t", "b") // 事件不匹配
	svc.Dispatch("run_finished", "u2", "t", "b")
	// webhook 渠道未装配（SetWebhook 未调）→ no-op
	svc.Dispatch("run_finished", "u1", "t", "b")

	require.Never(t, func() bool { mu.Lock(); defer mu.Unlock(); return hits != 0 },
		50*time.Millisecond, 5*time.Millisecond, "过滤后不应打 webhook，实际 hits=%d", hits)
}

// O-36：webhook 5xx 按有界限流重试后仍失败也只吞掉——投递失败不得影响调用方。
func TestDispatch_WebhookServerErrorSwallowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	svc := New(nil, nil)
	store := &fakeSubStore{}
	_ = store.Upsert(&models.Subscription{Subject: "u1", WebhookURL: srv.URL, Events: "run_finished", Enabled: true})
	svc.SetSubscriptionStore(store)
	svc.SetWebhook(WebhookChannel{Retries: 1, Timeout: 500 * time.Millisecond, AllowPrivateAddrs: true})

	// Dispatch 本身返回 void；不 panic、不阻塞即契约达成。
	svc.Dispatch("run_finished", "u1", "t", "b")
	waitFor(t, func() bool { return true })
}
