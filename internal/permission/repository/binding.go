package repository

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

type BindingRepository struct{ DB *gorm.DB }

func NewBindingRepository(db *gorm.DB) *BindingRepository { return &BindingRepository{DB: db} }

func (r *BindingRepository) Create(b *models.ComponentRoleBinding) error { return r.DB.Create(b).Error }

// ExistsActive reports whether an equivalent component grant that is still in
// force already exists (same component, subject and role). Mirrors
// PlatformRoleBindingRepository.ExistsActive: the approval flow's grant retry
// relies on it so a re-issued grant never stacks duplicate rows.
func (r *BindingRepository) ExistsActive(componentID uuid.UUID, subjectType, subjectID string, roleID uuid.UUID) (bool, error) {
	q := r.DB.Model(&models.ComponentRoleBinding{}).
		Where("component_id = ? AND subject_type = ? AND subject_id = ? AND component_role_id = ?",
			componentID, subjectType, subjectID, roleID)
	q = withActiveGrant(q, time.Now())
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *BindingRepository) ListByComponentID(componentID uuid.UUID) ([]models.ComponentRoleBinding, error) {
	var bindings []models.ComponentRoleBinding
	err := r.DB.Where("component_id = ?", componentID).Find(&bindings).Error
	return bindings, err
}

func (r *BindingRepository) Delete(id uuid.UUID) error {
	return r.DB.Delete(&models.ComponentRoleBinding{}, "id = ?", id).Error
}

// DeleteBySubject removes every component binding for a subject (user `sub` or
// group path). Used by the cascade-on-delete path (ACCESS-CONTROL §10 坑2):
// deleting a user/group/org must not leave orphan bindings that still grant
// access. Returns the number of rows removed.
func (r *BindingRepository) DeleteBySubject(subjectType, subjectID string) (int64, error) {
	res := r.DB.Where("subject_type = ? AND subject_id = ?", subjectType, subjectID).Delete(&models.ComponentRoleBinding{})
	return res.RowsAffected, res.Error
}

// expiredScope narrows a query to rows whose expires_at is a past timestamp.
// Shared by both binding tables' DeleteExpired and by the DryRun regression
// test, so the predicate under test is exactly the one production emits.
func expiredScope(q *gorm.DB, now time.Time) *gorm.DB {
	return q.Where("expires_at IS NOT NULL AND expires_at < ?", now)
}

// DeleteExpired physically removes grants whose expires_at is in the past.
// Authorization already ignores them (ListMatching filters on expiry), so this
// is the periodic cleanup that keeps the table from growing without bound
// (ACCOUNT-PERMISSION-MODEL §7.4).
func (r *BindingRepository) DeleteExpired(now time.Time) (int64, error) {
	res := expiredScope(r.DB, now).Delete(&models.ComponentRoleBinding{})
	return res.RowsAffected, res.Error
}

// ListMatching returns every ComponentRoleBinding on a component that applies
// to the subject: a direct `user` binding on the subject's `sub`, plus any
// `group` binding whose group the subject actually belongs to (so an empty
// groups slice simply skips the group branch).
//
// There is no local-user fallback. Before D3 the query started from
// `user_id = <local users.id>` and OR'ed the subject branch on top, so rows
// written before the §7 subject migration still resolved. D3 dropped that
// column (and the `users` table it pointed at), which leaves exactly one
// identity key — the Keycloak `sub` (§5.3) — and the DryRun regression test
// now asserts the emitted SQL has no `user_id` predicate at all.
//
// Expired grants (expires_at in the past) are excluded for the same reason as
// in PlatformRoleBindingRepository.ListMatching: this is the single path the
// authorization middleware resolves bindings through, so filtering anywhere
// else would leave an expired grant authorizing requests.
// ListMatching returns the bindings applying to (componentID, subject,
// groups) with expired grants excluded. The groups input is the authorization
// view (AuthzGroups): group paths (leading "/") plus KC group ids mixed in
// one list. Group rows match id-first (B4 根治): a row with subject_kc_id set
// only matches by id — a same-name group recreation cannot resurrect it —
// while rows still pending backfill (subject_kc_id empty) match by path so
// the transition window stays gapless.
func (r *BindingRepository) ListMatching(componentID uuid.UUID, subject string, groups []string) ([]models.ComponentRoleBinding, error) {
	var bindings []models.ComponentRoleBinding
	subjectConds := r.DB.Where("subject_type = ? AND subject_id = ?", "user", subject)
	paths, ids := SplitGroupKeys(groups)
	if len(paths) > 0 || len(ids) > 0 {
		var groupConds *gorm.DB
		if len(ids) > 0 {
			groupConds = r.DB.Where(
				"subject_type = ? AND subject_kc_id IN ?", "group", ids)
		}
		if len(paths) > 0 {
			legacy := r.DB.Where(
				"subject_type = ? AND (subject_kc_id = '' OR subject_kc_id IS NULL) AND subject_id IN ?",
				"group", paths)
			if groupConds != nil {
				groupConds = groupConds.Or(legacy)
			} else {
				groupConds = legacy
			}
		}
		subjectConds = subjectConds.Or(groupConds)
	}
	err := r.DB.Where("component_id = ?", componentID).Where(subjectConds).
		Where("expires_at IS NULL OR expires_at > ?", time.Now()).
		Find(&bindings).Error
	return bindings, err
}

// SplitGroupKeys partitions the authorization group list into group paths
// (leading "/", the KC groups-claim convention) and KC group ids (everything
// else). Users, PAT subjects and JWT groups all funnel through here.
func SplitGroupKeys(groups []string) (paths, ids []string) {
	for _, g := range groups {
		if g == "" {
			continue
		}
		if strings.HasPrefix(g, "/") {
			paths = append(paths, g)
		} else {
			ids = append(ids, g)
		}
	}
	return paths, ids
}

// DeleteBindingsByGroupKCID removes id-keyed group bindings when a KC group
// is deleted (session event poller / hub cascade). Rows pending backfill are
// NOT matched — their lifecycle is the path-keyed cascade's job.
func (r *BindingRepository) DeleteBindingsByGroupKCID(_ context.Context, kcGroupID string) (int64, error) {
	res := r.DB.Where("subject_type = ? AND subject_kc_id = ?", "group", kcGroupID).
		Delete(&models.ComponentRoleBinding{})
	return res.RowsAffected, res.Error
}
