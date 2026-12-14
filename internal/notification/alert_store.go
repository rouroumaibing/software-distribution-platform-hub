package notification

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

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
//
// The whole read-judge-write runs inside one transaction. Concurrent
// deliveries of the same fingerprint (Alertmanager fan-out) serialize here:
// the insert conflicts on the fingerprint primary key at most once, and the
// follow-up state read takes a row lock so two transactions can never both
// judge "resolved → firing" and double-notify.
func (s *GormAlertStore) UpsertFiring(in models.AlertNotification) (transition bool, err error) {
	err = s.db.Transaction(func(tx *gorm.DB) error {
		transition = false
		in.Status = "firing"
		create := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&in)
		if create.Error != nil {
			return create.Error
		}
		if create.RowsAffected == 1 {
			transition = true
			return nil
		}
		// 行已存在（本事务插入被冲突吸收，或并发方已写入）：行锁下读状态，
		// 已在 firing 则只刷新 lastSeenAt 吸收 repeatInterval 重复通知。
		var prev models.AlertNotification
		if qerr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("fingerprint = ?", in.Fingerprint).First(&prev).Error; qerr != nil {
			return qerr
		}
		if prev.Firing() {
			transition = false
			return tx.Model(&models.AlertNotification{}).
				Where("fingerprint = ?", in.Fingerprint).
				Updates(map[string]any{"last_seen_at": in.LastSeenAt, "updated_at": time.Now()}).Error
		}
		// resolved → firing：问题重新触发，视为一次新告警。
		transition = true
		return tx.Model(&models.AlertNotification{}).
			Where("fingerprint = ?", in.Fingerprint).
			Updates(map[string]any{
				"status": "firing", "last_seen_at": in.LastSeenAt,
				"resolved_at": nil, "title": in.Title, "body": in.Body,
				"severity": in.Severity, "updated_at": time.Now(),
			}).Error
	})
	return transition, err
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
