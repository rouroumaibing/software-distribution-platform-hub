package models

import (
	"encoding/json"
	"time"
)

// AlertNotification is one Alertmanager alert deduplicated by fingerprint
// (alerting-rules-design §2.4 第二档：hub 通知中枢). Alertmanager re-sends
// firing notifications every repeatInterval — the store absorbs repeats
// idempotently and only flips state on firing↔resolved transitions.
type AlertNotification struct {
	// Fingerprint is the Alertmanager per-alert stable key (dedup primary key).
	Fingerprint string `gorm:"size:64;primaryKey" json:"fingerprint"`

	// Alertname is labels.alertname — the rule name (RunnerOffline etc.).
	Alertname string `gorm:"size:256" json:"alertname"`

	// Severity is labels.severity (critical / warning per sdp-alerts.yaml 分组).
	Severity string `gorm:"size:32" json:"severity"`

	// Status is "firing" | "resolved". Only firing rows surface in the bell.
	Status string `gorm:"size:16;not null;default:firing" json:"status"`

	// Title / Body are the normalized display fields: title = labels.alertname,
	// body = annotations.summary（fallback description / message）.
	Title string `gorm:"size:256" json:"title"`
	Body  string `gorm:"size:1024" json:"body"`

	// Labels keeps the raw label set as JSON for audit / troubleshooting.
	Labels string `gorm:"size:1024" json:"labels"`

	FirstSeenAt time.Time  `json:"firstSeenAt"`
	LastSeenAt  time.Time  `json:"lastSeenAt"`
	ResolvedAt  *time.Time `json:"resolvedAt"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

func (AlertNotification) TableName() string { return "alert_notifications" }

// Firing reports whether the alert is currently firing.
func (a AlertNotification) Firing() bool { return a.Status == "firing" }

// LabelsMap decodes the stored label JSON; corrupt rows degrade to empty.
func (a AlertNotification) LabelsMap() map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(a.Labels), &out)
	return out
}
