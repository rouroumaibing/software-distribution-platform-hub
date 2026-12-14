package session

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/codec"
)

// ErrNotFound is returned by Get when no unexpired session matches the id.
var ErrNotFound = errors.New("session: not found")

type Repository struct {
	db *gorm.DB
}

func NewRepository(db *gorm.DB) *Repository { return &Repository{db: db} }

// Create inserts a new session row. KCToken is encrypted at rest; the caller
// passes the plaintext access token.
func (r *Repository) Create(ctx context.Context, s *Session) error {
	if s.KCToken != "" {
		enc, err := codec.Encrypt(s.KCToken)
		if err != nil {
			return err
		}
		s.KCToken = enc
	}
	return r.db.WithContext(ctx).Create(s).Error
}

// Get returns the unexpired session for id. KCToken is decrypted to plaintext.
func (r *Repository) Get(ctx context.Context, id string) (*Session, error) {
	var s Session
	if err := r.db.WithContext(ctx).Where("id = ? AND expires_at > ?", id, time.Now()).First(&s).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if s.KCToken != "" {
		pt, err := codec.Decrypt(s.KCToken)
		if err != nil {
			return nil, err
		}
		s.KCToken = pt
	}
	return &s, nil
}

// GroupsList decodes the JSON-encoded groups column.
func (s *Session) GroupsList() []string {
	if s.Groups == "" {
		return nil
	}
	var g []string
	_ = json.Unmarshal([]byte(s.Groups), &g)
	return g
}

func (r *Repository) Delete(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).Where("id = ?", id).Delete(&Session{}).Error
}

// DeleteBySubject revokes every session of a subject (used after password
// change so stale sessions cannot be reused).
func (r *Repository) DeleteBySubject(ctx context.Context, subject string) error {
	return r.db.WithContext(ctx).Where("subject = ?", subject).Delete(&Session{}).Error
}

// GroupIDsList decodes the JSON-encoded group-id column (KC group ids, the
// id half of id-keyed binding matching). Empty for sessions not yet refreshed
// against the directory.
func (s *Session) GroupIDsList() []string {
	if s.GroupIDs == "" {
		return nil
	}
	var g []string
	_ = json.Unmarshal([]byte(s.GroupIDs), &g)
	return g
}

// UpdateGroups persists a refreshed membership view: paths (token-claim
// equivalent, ancestor-expanded) + KC group ids, marking the session fresh.
// Called by the session verifier when groups_checked_at falls behind the
// refresh TTL.
func (r *Repository) UpdateGroups(ctx context.Context, id string, paths, ids []string, now time.Time) error {
	p, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	i, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return r.db.WithContext(ctx).Model(&Session{}).Where("id = ?", id).Updates(map[string]any{
		"groups":            string(p),
		"group_ids":         string(i),
		"groups_checked_at": now,
	}).Error
}

// TouchGroupsCheckedAt marks the session fresh without changing the membership
// view (the re-resolution failed but the cached view stays authoritative).
func (r *Repository) TouchGroupsCheckedAt(ctx context.Context, id string, now time.Time) error {
	return r.db.WithContext(ctx).Model(&Session{}).Where("id = ?", id).
		UpdateColumn("groups_checked_at", now).Error
}

// MarkGroupsStaleForSubjects resets groups_checked_at for every session of
// the given subjects, so their next request re-resolves membership against
// Keycloak. Driven by the group-change event poller: KC membership edits take
// effect on the affected user's next request instead of at re-login.
func (r *Repository) MarkGroupsStaleForSubjects(ctx context.Context, subjects []string) error {
	if len(subjects) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&Session{}).
		Where("subject IN ?", subjects).
		UpdateColumn("groups_checked_at", time.Unix(0, 0)).Error
}
