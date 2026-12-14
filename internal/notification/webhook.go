package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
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
	// transports); zero value builds one with Timeout below and the SSRF
	// guard dialer.
	Client *http.Client
	// Timeout bounds a single attempt; zero defaults to 10s.
	Timeout time.Duration
	// Retries is the number of extra attempts after the first failure;
	// zero defaults to 2 (3 attempts total).
	Retries int
	// AllowPrivateAddrs opts out of the SSRF guard (loopback / private /
	// link-local destination hosts). Only wiring-time code may set it —
	// httptest-based tests and self-observing deployments; user-supplied
	// webhook destinations always go through the guard.
	AllowPrivateAddrs bool
}

type webhookPayload struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	Timestamp string `json:"timestamp"`
}

// isForbiddenWebhookIP reports whether ip points at infrastructure the
// webhook must not be able to reach: loopback, RFC1918 / CGNAT / IPv6
// unique-local private ranges, link-local (cloud metadata endpoints live
// there), and unspecified.
func isForbiddenWebhookIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() ||
		ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	// CGNAT 100.64.0.0/10 (RFC 6598): not covered by IsPrivate, but some
	// cloud metadata endpoints (e.g. Alibaba 100.100.200.200) live inside it.
	if v4 := ip.To4(); v4 != nil {
		return v4[0] == 100 && v4[1] >= 64 && v4[1] < 128
	}
	return false
}

// validateWebhookDest resolves dest and rejects it when every use would be
// refused by the guard dialer. Also enforces the http/https scheme.
func validateWebhookDest(dest string) error {
	u, err := url.Parse(dest)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("webhook dest must be an http/https URL")
	}
	ips, err := net.LookupIP(u.Hostname())
	if err != nil {
		return fmt.Errorf("webhook host resolve: %w", err)
	}
	for _, ip := range ips {
		if isForbiddenWebhookIP(ip) {
			return fmt.Errorf("webhook host resolves to a forbidden address (%s)", ip)
		}
	}
	return nil
}

// guardedDialContext resolves addr itself and dials the literal IP it just
// validated, so no window exists between the SSRF check and the connection.
func guardedDialContext(ctx context.Context, timeout time.Duration, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("webhook host resolve: %w", err)
	}
	var dialed net.IP
	for _, ip := range ips {
		if !isForbiddenWebhookIP(ip.IP) {
			dialed = ip.IP
			break
		}
	}
	if dialed == nil {
		return nil, fmt.Errorf("webhook host %s resolves only to forbidden addresses", host)
	}
	d := net.Dialer{Timeout: timeout}
	return d.DialContext(ctx, network, net.JoinHostPort(dialed.String(), port))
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
		if w.AllowPrivateAddrs {
			client = &http.Client{Timeout: timeout}
		} else {
			if err := validateWebhookDest(dest); err != nil {
				return err
			}
			client = &http.Client{
				Timeout: timeout,
				Transport: &http.Transport{
					DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						return guardedDialContext(ctx, timeout, network, addr)
					},
				},
			}
		}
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
