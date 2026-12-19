package session

// Membership freshness (安全加固 B3): the login-time groups snapshot must not
// outlive a bounded TTL, and KC-side group edits must take effect without
// re-login. Two mechanisms cooperate:
//
//  1. RefreshIfNeeded — the session verifier calls it per request; when the
//     session's groups_checked_at falls behind the TTL the membership view is
//     re-resolved from the Keycloak directory (direct memberships expanded
//     with ancestors), the diff is audited, and the row is updated. A failing
//     re-resolution keeps the cached view authoritative (fail-open for
//     availability; mechanism 2 covers pushes when KC is reachable).
//  2. GroupEventPoller — polls KC admin events; group-membership changes mark
//     the affected user's sessions stale immediately (next request
//     re-resolves), group deletions trigger id-keyed binding cleanup.

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// DefaultGroupsRefreshTTL bounds how long a session may act on the previous
// membership view before the next request re-resolves it.
const DefaultGroupsRefreshTTL = 5 * time.Minute

// FetchMembership resolves the current membership view for a session's
// subject: group paths (ancestor-expanded, mirroring the token `groups`
// claim) plus the KC group ids of the same set.
type FetchMembership func(ctx context.Context) (paths, ids []string, err error)

// RefreshAuditor records membership diffs. Nil-safe: when nil the diff is
// only logged.
type RefreshAuditor interface {
	Record(entry permmodels.AuditLog)
}

// Store is the persistence surface RefreshIfNeeded needs (implemented by
// *Repository; an interface so tests inject fakes without a DB).
type Store interface {
	UpdateGroups(ctx context.Context, id string, paths, ids []string, now time.Time) error
	TouchGroupsCheckedAt(ctx context.Context, id string, now time.Time) error
}

// PollerStore is the persistence surface the group event poller needs.
type PollerStore interface {
	MarkGroupsStaleForSubjects(ctx context.Context, subjects []string) error
}

// equalStrings compares two unsorted string sets.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, s := range a {
		seen[s] = struct{}{}
	}
	for _, s := range b {
		if _, ok := seen[s]; !ok {
			return false
		}
	}
	return true
}

// diffStrings returns what is in next but not prev, and vice versa.
func diffStrings(prev, next []string) (added, removed []string) {
	old := make(map[string]struct{}, len(prev))
	for _, s := range prev {
		old[s] = struct{}{}
	}
	cur := make(map[string]struct{}, len(next))
	for _, s := range next {
		cur[s] = struct{}{}
	}
	for _, s := range next {
		if _, ok := old[s]; !ok {
			added = append(added, s)
		}
	}
	for _, s := range prev {
		if _, ok := cur[s]; !ok {
			removed = append(removed, s)
		}
	}
	return added, removed
}

// RefreshIfNeeded re-resolves the membership view when the session's view is
// older than ttl. Returns true when the session's identity changed (callers
// typically only care that the row is now fresh). Failures are logged and
// leave the cached view in place with a bumped checked_at.
func RefreshIfNeeded(
	ctx context.Context,
	s *Session,
	fetch FetchMembership,
	store Store,
	audit RefreshAuditor,
	ttl time.Duration,
) bool {
	if s == nil || fetch == nil || store == nil {
		return false
	}
	if time.Since(s.GroupsCheckedAt) <= ttl {
		return false
	}
	paths, ids, err := fetch(ctx)
	if err != nil {
		// KC unreachable / subject deleted mid-flight: keep acting on the
		// cached view rather than locking the user out of the platform, and
		// bump checked_at so we do not retry on every request.
		applog.Warnf("session: groups re-resolve failed for subject=%s session=%s: %v (keeping cached view)", s.Subject, s.ID, err)
		_ = store.TouchGroupsCheckedAt(ctx, s.ID, time.Now())
		return false
	}
	prev := s.GroupsList()
	added, removed := []string{}, []string{}
	if !equalStrings(prev, paths) {
		added, removed = diffStrings(prev, paths)
	}
	if uerr := store.UpdateGroups(ctx, s.ID, paths, ids, time.Now()); uerr != nil {
		applog.Warnf("session: groups update failed for subject=%s session=%s: %v", s.Subject, s.ID, uerr)
		return false
	}
	if len(added) > 0 || len(removed) > 0 {
		applog.Infof("session: groups changed for subject=%s added=%v removed=%v", s.Subject, added, removed)
		if audit != nil {
			audit.Record(permmodels.AuditLog{
				Timestamp:    time.Now(),
				SubjectType:  "user",
				Subject:      s.Subject,
				Action:       "session:groups:refresh",
				ResourceType: "session",
				ResourceID:   s.ID,
				Result:       "success",
				Detail:       "membership re-resolved from keycloak: added=[" + strings.Join(added, ",") + "] removed=[" + strings.Join(removed, ",") + "]",
			})
		}
	}
	// Propagate the refreshed view into the in-flight session row so this
	// request already authorizes against fresh data.
	s.Groups = mustMarshal(paths)
	s.GroupIDs = mustMarshal(ids)
	s.GroupsCheckedAt = time.Now()
	return true
}

func mustMarshal(v []string) string {
	return MarshalStrings(v)
}

// MarshalStrings encodes a string slice for the groups / group_ids columns.
// An unencodable value yields the empty string, which the decoders read as
// "no membership" rather than failing the caller.
func MarshalStrings(v []string) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

// GroupDeletedCleaner removes id-keyed group bindings when Keycloak reports a
// group deletion. Implemented by the binding repositories (permission side).
type GroupDeletedCleaner interface {
	DeleteBindingsByGroupKCID(ctx context.Context, kcGroupID string) (int64, error)
}

// GroupEventPoller consumes KC admin events and drives session staleness:
//   - groups/{gid}/members/{uid} events → mark that user's sessions stale
//     (next request re-resolves; revocation latency ≈ poll interval).
//   - groups/{gid} DELETE events → id-keyed binding cleanup via cleaners, so
//     a group deleted outside the hub (KC console) cannot leave a grant that
//     a same-name recreation would resurrect.
type GroupEventPoller struct {
	repo       PollerStore
	listEvents func(ctx context.Context) ([]keycloak.AdminEvent, error)
	cleaners   []GroupDeletedCleaner
	interval   time.Duration
	lastSeen   int64 // epoch millis; events strictly newer are processed
	failures   int
}

// NewGroupEventPoller wires the poller. lastSeen starts at "now": historical
// events are already reflected in bindings/sessions by hub-side cascades;
// replaying them at startup would only cause redundant stale-marking.
func NewGroupEventPoller(
	repo PollerStore,
	listEvents func(ctx context.Context) ([]keycloak.AdminEvent, error),
	cleaners []GroupDeletedCleaner,
	interval time.Duration,
) *GroupEventPoller {
	return &GroupEventPoller{
		repo:       repo,
		listEvents: listEvents,
		cleaners:   cleaners,
		interval:   interval,
		lastSeen:   time.Now().UnixMilli(),
	}
}

// Run blocks, polling at the configured interval. Cancel ctx to stop.
func (p *GroupEventPoller) Run(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.poll(ctx)
		}
	}
}

func (p *GroupEventPoller) poll(ctx context.Context) {
	events, err := p.listEvents(ctx)
	if err != nil {
		p.failures++
		// The first failure and every 20th are logged: the admin-events
		// endpoint needs a view-events-class SA role — a permission gap must
		// be visible in logs, but a persistent gap must not flood them.
		if p.failures == 1 || p.failures%20 == 0 {
			applog.Warnf("session: group event poll failed (attempt %d): %v", p.failures, err)
		}
		return
	}
	p.failures = 0
	for _, ev := range events {
		if ev.Time <= p.lastSeen {
			continue
		}
		if ev.Time > p.lastSeen {
			p.lastSeen = ev.Time
		}
		p.handle(ctx, ev)
	}
}

// handle dispatches one admin event. resourcePath conventions:
//   - "groups/{gid}/members/{uid}" — membership add/remove
//   - "groups/{gid}" with operationType DELETE — group deletion
func (p *GroupEventPoller) handle(ctx context.Context, ev keycloak.AdminEvent) {
	const prefix = "groups/"
	if !strings.HasPrefix(ev.ResourcePath, prefix) {
		return
	}
	rest := strings.TrimPrefix(ev.ResourcePath, prefix)
	if idx := strings.Index(rest, "/members/"); idx >= 0 {
		uid := rest[idx+len("/members/"):]
		if uid == "" || p.repo == nil {
			return
		}
		if err := p.repo.MarkGroupsStaleForSubjects(ctx, []string{uid}); err != nil {
			applog.Warnf("session: stale-mark failed for subject=%s: %v", uid, err)
			return
		}
		applog.Infof("session: group membership change in keycloak, session marked stale subject=%s path=%s op=%s", uid, ev.ResourcePath, ev.OperationType)
		return
	}
	if ev.OperationType != "DELETE" {
		return
	}
	gid := strings.TrimSuffix(rest, "/")
	if gid == "" {
		return
	}
	for _, cl := range p.cleaners {
		n, err := cl.DeleteBindingsByGroupKCID(ctx, gid)
		if err != nil {
			applog.Warnf("session: group-deleted binding cleanup failed group=%s: %v", gid, err)
			continue
		}
		if n > 0 {
			applog.Infof("session: cleared %d id-keyed binding(s) for deleted keycloak group %s", n, gid)
		}
	}
}
