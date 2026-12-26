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

// Create inserts a binding row as-is: it does NOT resolve a group path to
// its Keycloak id. Every writer of subject_type=group rows must resolve
// subject_kc_id before calling this (BindingService.Create does; the component
// owner auto-bind resolves through ComponentService.WithGroupResolver) — a
// group row with an empty subject_kc_id matches nothing in ListMatching and
// cannot be reclaimed by DeleteBindingsByGroupKCID (hub#111).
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

// ListMatching returns the bindings applying to (componentID, subject,
// groups) with expired grants excluded: a direct `user` binding on the
// subject's Keycloak `sub` (§5.3, the only identity key), plus any `group`
// binding whose group the subject belongs to (an empty groups slice simply
// skips the group branch).
//
// Group rows match by KC group id only (the groups input is the
// authorization view, AuthzGroups). A group binding is id-keyed at creation,
// so a same-name group recreated in Keycloak under a new id can never inherit
// the grant; the display path in subject_id is never a match key.
//
// Expired grants are excluded here rather than only at the API edge because
// this is the single path the authorization middleware resolves bindings
// through: filtering anywhere else would leave an expired grant authorizing
// requests.
func (r *BindingRepository) ListMatching(componentID uuid.UUID, subject string, groups []string) ([]models.ComponentRoleBinding, error) {
	var bindings []models.ComponentRoleBinding
	subjectConds := r.DB.Where("subject_type = ? AND subject_id = ?", "user", subject)
	if ids := GroupIDs(groups); len(ids) > 0 {
		subjectConds = subjectConds.Or(r.DB.Where(
			"subject_type = ? AND subject_kc_id IN ?", "group", ids))
	}
	err := r.DB.Where("component_id = ?", componentID).Where(subjectConds).
		Where("expires_at IS NULL OR expires_at > ?", time.Now()).
		Find(&bindings).Error
	return bindings, err
}

// GroupIDs keeps the KC group ids from an authorization group list and drops
// group paths (leading "/", the KC groups-claim convention). Paths are display
// names; only ids key a binding.
func GroupIDs(groups []string) []string {
	var ids []string
	for _, g := range groups {
		if g != "" && !strings.HasPrefix(g, "/") {
			ids = append(ids, g)
		}
	}
	return ids
}

// DeleteBindingsByGroupKCID removes every group binding held by a deleted
// KC group (session event poller / hub cascade). Bindings are id-keyed, so
// this is the one delete path for group rows; subject_id is display only.
func (r *BindingRepository) DeleteBindingsByGroupKCID(_ context.Context, kcGroupID string) (int64, error) {
	res := r.DB.Where("subject_type = ? AND subject_kc_id = ?", "group", kcGroupID).
		Delete(&models.ComponentRoleBinding{})
	return res.RowsAffected, res.Error
}
