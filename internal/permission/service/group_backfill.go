package service

// GroupIDBackfill (安全加固 B4 根治): converts path-keyed group bindings to
// id-keyed ones. subject_id keeps the human-readable path; subject_kc_id
// gets the durable KC group id. Once set, a binding only matches by id — a
// same-name group recreation yields a new id and can no longer resurrect the
// grant. Rows whose path no longer resolves (group deleted outside the hub)
// are left untouched and reported, so operators can clean them up explicitly
// instead of the backfill silently re-pointing dead grants at a future
// same-name group.

import (
	"context"

	"gorm.io/gorm"
)

// GroupIDResolver is the narrow KC capability the backfill needs: resolve a
// full group path to the current KC group id.
type GroupIDResolver interface {
	GetGroupByName(ctx context.Context, path string) (string, error)
}

// Backfill binding tables. Keep the literals in one place — the two tables
// share the subject_id/subject_kc_id shape but no Go parent type.
var backfillTables = []string{"component_role_bindings", "platform_role_bindings"}

// GroupBindingRow is one pending row from either table.
type GroupBindingRow struct {
	Table     string
	ID        string
	SubjectID string
}

// BackfillStore is the persistence surface (implemented by gormBackfillStore;
// an interface so tests inject fakes without a DB).
type BackfillStore interface {
	PendingGroupRows(ctx context.Context, table string) ([]GroupBindingRow, error)
	SetGroupKCID(ctx context.Context, table, id, kcID string) error
}

type gormBackfillStore struct{ db *gorm.DB }

func (s gormBackfillStore) PendingGroupRows(ctx context.Context, table string) ([]GroupBindingRow, error) {
	var rows []GroupBindingRow
	err := s.db.WithContext(ctx).Table(table).
		Select("id, subject_id").
		Where("subject_type = ? AND (subject_kc_id = '' OR subject_kc_id IS NULL)", "group").
		Scan(&rows).Error
	return rows, err
}

func (s gormBackfillStore) SetGroupKCID(ctx context.Context, table, id, kcID string) error {
	return s.db.WithContext(ctx).Table(table).
		Where("id = ?", id).
		Update("subject_kc_id", kcID).Error
}

// GroupIDBackfill scans both binding tables.
type GroupIDBackfill struct {
	store BackfillStore
	kc    GroupIDResolver
}

func NewGroupIDBackfill(db *gorm.DB, kc GroupIDResolver) *GroupIDBackfill {
	return &GroupIDBackfill{store: gormBackfillStore{db: db}, kc: kc}
}

// BackfillStats summarizes one run.
type BackfillStats struct {
	Resolved int // rows that gained a subject_kc_id
	Failed   int // rows whose path no longer resolves (dangling)
}

// Run performs one pass over both tables. It is idempotent and cheap when
// there is nothing left to convert; the caller decides the cadence (startup
// + periodic) to bound the legacy matching window.
func (b *GroupIDBackfill) Run(ctx context.Context) (BackfillStats, error) {
	stats := BackfillStats{}
	for _, table := range backfillTables {
		rows, err := b.store.PendingGroupRows(ctx, table)
		if err != nil {
			return stats, err
		}
		for _, r := range rows {
			kcID, rerr := b.kc.GetGroupByName(ctx, r.SubjectID)
			if rerr != nil || kcID == "" {
				stats.Failed++
				continue
			}
			if uerr := b.store.SetGroupKCID(ctx, table, r.ID, kcID); uerr != nil {
				return stats, uerr
			}
			stats.Resolved++
		}
	}
	return stats, nil
}
