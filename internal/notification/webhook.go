package notification

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Channel is one outbound notification transport (O-36). A channel delivers
// to a per-subscription destination string — an email address for SMTP, a
// webhook URL for WebhookChannel. The signature matches Mailer.Send, so
// SMTPMailer satisfies Channel; Dispatch keeps the two wired separately so
// the email path stays byte-identical.
type Channel interface {
	Send(dest, subject, body string) error
}

// WebhookChannel POSTs a JSON payload to the subscription's webhook URL
// (O-36: the IM-adapter escape hatch — 飞书/钉钉/Slack 兼容入口都能收一个
// JSON POST). Delivery is best-effort with bounded retries; failures are
// swallowed by Dispatch exactly like email.
type WebhookChannel struct {
	// Client overrides the HTTP client (tests inject httptest-friendly
	// transport); zero value builds one with Timeout below.
	Client *http.Client
	// Timeout bounds a single attempt; zero defaults to 10s.
	Timeout time.Duration
	// Retries is the number of extra attempts after the first failure;
	// zero defaults to 2 (3 attempts total).
	Retries int
}

type webhookPayload struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	Timestamp string `json:"timestamp"`
}

func (w WebhookChannel) Send(dest, subject, body string) error {
	if dest == "" {
		return fmt.Errorf("webhook 未配置（subscription.webhookUrl 为空）")
	}
	payload, err := json.Marshal(webhookPayload{
		Title:     subject,
		Body:      body,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return fmt.Errorf("webhook payload: %w", err)
	}

	timeout := w.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	retries := w.Retries
	if retries == 0 {
		retries = 2
	}
	client := w.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			// 基础线性退避：第二次 500ms、第三次 1s；发送在独立 goroutine
			// 里跑，阻塞的是投递协程而非请求路径。
			time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}
		req, err := http.NewRequest(http.MethodPost, dest, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("webhook request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		resp.Body.Close()
		// 2xx 即成功；4xx 不重试（目标明确拒绝，重试无意义）；5xx/其他可重试。
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("webhook status %d", resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return lastErr
		}
	}
	return fmt.Errorf("webhook retries exhausted: %w", lastErr)
}
