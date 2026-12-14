package service

import (
	"context"
	"errors"
	"testing"
)

type fakeBackfillStore struct {
	rows    map[string][]GroupBindingRow
	set     []string // "table:id:kcID" 记录
	failRow string   // 该 id 的 Update 报错
}

func (f *fakeBackfillStore) PendingGroupRows(_ context.Context, table string) ([]GroupBindingRow, error) {
	return f.rows[table], nil
}

func (f *fakeBackfillStore) SetGroupKCID(_ context.Context, table, id, kcID string) error {
	if id == f.failRow {
		return errors.New("db write failed")
	}
	f.set = append(f.set, table+":"+id+":"+kcID)
	return nil
}

type fakeResolver struct {
	paths map[string]string // path → kc id
	err   error
}

func (f fakeResolver) GetGroupByName(_ context.Context, path string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.paths[path], nil
}

func TestGroupIDBackfill_ResolvedAndDangling(t *testing.T) {
	store := &fakeBackfillStore{rows: map[string][]GroupBindingRow{
		"component_role_bindings": {
			{Table: "component_role_bindings", ID: "c1", SubjectID: "/org:team-a"},
			{Table: "component_role_bindings", ID: "c2", SubjectID: "/deleted-group"},
		},
		"platform_role_bindings": {
			{Table: "platform_role_bindings", ID: "p1", SubjectID: "/org:team-a"},
		},
	}}
	// /deleted-group 已不存在（KC 控制台直删）——dangling，不得改写。
	res := fakeResolver{paths: map[string]string{"/org:team-a": "kc-1"}}
	b := &GroupIDBackfill{store: store, kc: res}
	stats, err := b.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if stats.Resolved != 2 || stats.Failed != 1 {
		t.Fatalf("stats mismatch: %+v", stats)
	}
	if len(store.set) != 2 {
		t.Fatalf("two rows must be converted: %v", store.set)
	}
	for _, entry := range store.set {
		if entry == "platform_role_bindings:p1:kc-1" || entry == "component_role_bindings:c1:kc-1" {
			continue
		}
		t.Fatalf("unexpected conversion: %s", entry)
	}
}

func TestGroupIDBackfill_StoreWriteFailureAborts(t *testing.T) {
	store := &fakeBackfillStore{
		rows: map[string][]GroupBindingRow{
			"component_role_bindings": {{Table: "component_role_bindings", ID: "c1", SubjectID: "/org:team-a"}},
		},
		failRow: "c1",
	}
	res := fakeResolver{paths: map[string]string{"/org:team-a": "kc-1"}}
	b := &GroupIDBackfill{store: store, kc: res}
	if _, err := b.Run(context.Background()); err == nil {
		t.Fatalf("store write failure must surface")
	}
}

func TestGroupIDBackfill_EmptyIsNoop(t *testing.T) {
	store := &fakeBackfillStore{rows: map[string][]GroupBindingRow{}}
	b := &GroupIDBackfill{store: store, kc: fakeResolver{}}
	stats, err := b.Run(context.Background())
	if err != nil || stats.Resolved != 0 || stats.Failed != 0 {
		t.Fatalf("empty pending set must be a clean noop: %+v %v", stats, err)
	}
}
