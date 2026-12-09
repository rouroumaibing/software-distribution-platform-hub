package notification

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/notification/models"
)

// GormAlertStore persists alert_notifications (alerting-rules-design §2.4
// 第二档). Fingerprint is the dedup key; UpsertFiring absorbs Alertmanager
// repeatInterval repeats idempotently and reports state transitions so the
// caller fans out only when a problem newly fires or re-fires.
type GormAlertStore struct{ db *gorm.DB }

func NewGormAlertStore(db *gorm.DB) *GormAlertStore { return &GormAlertStore{db: db} }

// UpsertFiring records (or refreshes) a firing alert. Transition is true when
// the alert newly entered firing (new row, or previously resolved re-fire) —
// that is the only moment subscriptions get notified.
func (s *GormAlertStore) UpsertFiring(in models.AlertNotification) (transition bool, err error) {
	var prev models.AlertNotification
	qerr := s.db.Where("fingerprint = ?", in.Fingerprint).First(&prev).Error
	switch {
	case errors.Is(qerr, gorm.ErrRecordNotFound):
		in.Status = "firing"
		if cerr := s.db.Create(&in).Error; cerr != nil {
			return false, cerr
		}
		return true, nil
	case qerr != nil:
		return false, qerr
	}
	if prev.Firing() {
		// 已在 firing：刷新 lastSeenAt 即吸收 repeatInterval 重复通知，
		// 不翻状态、不触发外发。
		return false, s.db.Model(&models.AlertNotification{}).
			Where("fingerprint = ?", in.Fingerprint).
			Updates(map[string]any{"last_seen_at": in.LastSeenAt, "updated_at": time.Now()}).Error
	}
	// resolved → firing：问题重新触发，视为一次新告警。
	return true, s.db.Model(&models.AlertNotification{}).
		Where("fingerprint = ?", in.Fingerprint).
		Updates(map[string]any{
			"status": "firing", "last_seen_at": in.LastSeenAt,
			"resolved_at": nil, "title": in.Title, "body": in.Body,
			"severity": in.Severity, "updated_at": time.Now(),
		}).Error
}

// MarkResolved flips a firing alert to resolved. Unknown fingerprints are a
// no-op（Alertmanager 状态权威；hub 不为从未见过的告警补 resolved 行）.
func (s *GormAlertStore) MarkResolved(fingerprint string, at time.Time) error {
	return s.db.Model(&models.AlertNotification{}).
		Where("fingerprint = ? AND status = ?", fingerprint, "firing").
		Updates(map[string]any{"status": "resolved", "resolved_at": at, "updated_at": at}).Error
}

// ListFiring returns firing alerts, most recently seen first (bell feed order).
func (s *GormAlertStore) ListFiring(limit int) ([]models.AlertNotification, error) {
	if limit <= 0 {
		limit = 50
	}
	out := make([]models.AlertNotification, 0, limit)
	err := s.db.Where("status = ?", "firing").
		Order("last_seen_at DESC").Limit(limit).Find(&out).Error
	return out, err
}
