package session

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// --- fakes -------------------------------------------------------------

type fakeStore struct {
	updated   []string // session ids passed to UpdateGroups
	paths     []string
	ids       []string
	touched   []string
	updateErr error
}

func (f *fakeStore) UpdateGroups(_ context.Context, id string, paths, ids []string, _ time.Time) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	f.updated = append(f.updated, id)
	f.paths, f.ids = paths, ids
	return nil
}

func (f *fakeStore) TouchGroupsCheckedAt(_ context.Context, id string, _ time.Time) error {
	f.touched = append(f.touched, id)
	return nil
}

type fakeAuditor struct {
	entries []permmodels.AuditLog
}

func (a *fakeAuditor) Record(e permmodels.AuditLog) { a.entries = append(a.entries, e) }

func staleSession(id, subject string, paths ...string) *Session {
	raw, _ := json.Marshal(paths)
	return &Session{ID: id, Subject: subject, Groups: string(raw), GroupsCheckedAt: time.Time{}}
}

// --- RefreshIfNeeded ---------------------------------------------------

func TestRefreshIfNeeded_SkipsFreshSession(t *testing.T) {
	s := &Session{ID: "s1", Subject: "u1", GroupsCheckedAt: time.Now().Add(-time.Minute)}
	store := &fakeStore{}
	called := 0
	fetch := func(context.Context) ([]string, []string, error) {
		called++
		return nil, nil, nil
	}
	if RefreshIfNeeded(context.Background(), s, fetch, store, nil, DefaultGroupsRefreshTTL) {
		t.Fatalf("fresh session must not refresh")
	}
	if called != 0 || len(store.updated) != 0 {
		t.Fatalf("fresh session must not fetch or update")
	}
}

func TestRefreshIfNeeded_UpdatesAndPropagates(t *testing.T) {
	// 8h 陈旧快照 → 重解析后 paths/ids 落行、in-flight 身份同步刷新。
	s := staleSession("s1", "u1", "/team-x")
	store := &fakeStore{}
	aud := &fakeAuditor{}
	fetch := func(context.Context) ([]string, []string, error) {
		return []string{"/team-y"}, []string{"g-id-1"}, nil
	}
	if !RefreshIfNeeded(context.Background(), s, fetch, store, aud, DefaultGroupsRefreshTTL) {
		t.Fatalf("stale session with changed groups must refresh")
	}
	if len(store.updated) != 1 || store.updated[0] != "s1" {
		t.Fatalf("row not updated: %+v", store)
	}
	if len(store.ids) != 1 || store.ids[0] != "g-id-1" {
		t.Fatalf("ids not persisted: %v", store.ids)
	}
	if got := s.GroupsList(); len(got) != 1 || got[0] != "/team-y" {
		t.Fatalf("in-flight groups not propagated: %v", got)
	}
	if len(aud.entries) != 1 {
		t.Fatalf("group diff must be audited: %+v", aud.entries)
	}
	if aud.entries[0].Action != "session:groups:refresh" || aud.entries[0].Subject != "u1" {
		t.Fatalf("audit entry mismatch: %+v", aud.entries[0])
	}
}

func TestRefreshIfNeeded_FetchFailureKeepsCachedView(t *testing.T) {
	s := staleSession("s1", "u1", "/team-x")
	store := &fakeStore{}
	fetch := func(context.Context) ([]string, []string, error) {
		return nil, nil, errors.New("kc down")
	}
	if RefreshIfNeeded(context.Background(), s, fetch, store, nil, DefaultGroupsRefreshTTL) {
		t.Fatalf("failed re-resolution must not report change")
	}
	if len(store.touched) != 1 {
		t.Fatalf("checked_at must be bumped to avoid per-request retry storms")
	}
	if got := s.GroupsList(); len(got) != 1 || got[0] != "/team-x" {
		t.Fatalf("cached view must stay authoritative: %v", got)
	}
}

// --- GroupEventPoller ---------------------------------------------------

type fakePollerStore struct {
	stale [][]string
}

func (f *fakePollerStore) MarkGroupsStaleForSubjects(_ context.Context, subjects []string) error {
	f.stale = append(f.stale, subjects)
	return nil
}

type fakeCleaner struct {
	deleted []string
}

func (c *fakeCleaner) DeleteBindingsByGroupKCID(_ context.Context, kcGroupID string) (int64, error) {
	c.deleted = append(c.deleted, kcGroupID)
	return 1, nil
}

func pollerEvents(evs ...keycloak.AdminEvent) func(context.Context) ([]keycloak.AdminEvent, error) {
	return func(context.Context) ([]keycloak.AdminEvent, error) { return evs, nil }
}

func TestGroupEventPoller_MembershipChangeStalesUserSessions(t *testing.T) {
	store := &fakePollerStore{}
	p := NewGroupEventPoller(store, pollerEvents(
		keycloak.AdminEvent{Time: time.Now().UnixMilli() + 1, OperationType: "CREATE", ResourcePath: "groups/g9/members/u42"},
	), nil, time.Hour)
	p.poll(context.Background())
	if len(store.stale) != 1 || store.stale[0][0] != "u42" {
		t.Fatalf("membership change must stale-mark the member's sessions: %+v", store.stale)
	}
}

func TestGroupEventPoller_GroupDeleteClearsIdKeyedBindings(t *testing.T) {
	store := &fakePollerStore{}
	cl := &fakeCleaner{}
	p := NewGroupEventPoller(store, pollerEvents(
		keycloak.AdminEvent{Time: time.Now().UnixMilli() + 1, OperationType: "DELETE", ResourcePath: "groups/g9"},
	), []GroupDeletedCleaner{cl}, time.Hour)
	p.poll(context.Background())
	if len(cl.deleted) != 1 || cl.deleted[0] != "g9" {
		t.Fatalf("group delete must trigger id-keyed binding cleanup: %v", cl.deleted)
	}
	if len(store.stale) != 0 {
		t.Fatalf("group delete must not stale-mark (no member list available): %+v", store.stale)
	}
}

func TestGroupEventPoller_IgnoresOldAndForeignEvents(t *testing.T) {
	store := &fakePollerStore{}
	cl := &fakeCleaner{}
	// lastSeen = now → 旧事件（Time <= lastSeen）与成员路径以外的资源均忽略。
	p := NewGroupEventPoller(store, pollerEvents(
		keycloak.AdminEvent{Time: time.Now().UnixMilli() - 1000, OperationType: "DELETE", ResourcePath: "groups/g9"},
		keycloak.AdminEvent{Time: time.Now().UnixMilli() + 1, OperationType: "DELETE", ResourcePath: "users/u1"},
		keycloak.AdminEvent{Time: time.Now().UnixMilli() + 2, OperationType: "UPDATE", ResourcePath: "groups/g9"},
	), []GroupDeletedCleaner{cl}, time.Hour)
	p.poll(context.Background())
	if len(cl.deleted) != 0 || len(store.stale) != 0 {
		t.Fatalf("old/foreign/no-op events must be ignored: cleaned=%v stale=%v", cl.deleted, store.stale)
	}
}
