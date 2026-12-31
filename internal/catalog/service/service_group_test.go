package service

import (
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

type fakeGroupStore struct {
	rows      map[uuid.UUID]*models.ServiceGroup
	services  map[uuid.UUID][]string // group id → live service names
	varGroups map[uuid.UUID]int64    // group id → live variable-group count
	updated   *models.ServiceGroup
	cascaded  bool
	err       error
	// createErr lets a test inject the driver error Create would really
	// return on a unique-index hit (SQLSTATE 23505 text, the shape
	// common.IsUniqueViolation falls back on).
	createErr error
}

func newFakeGroupStore() *fakeGroupStore {
	return &fakeGroupStore{rows: map[uuid.UUID]*models.ServiceGroup{}, services: map[uuid.UUID][]string{}, varGroups: map[uuid.UUID]int64{}}
}

func (f *fakeGroupStore) Create(g *models.ServiceGroup) error {
	if g.ID == uuid.Nil {
		g.ID = uuid.New()
	}
	if f.createErr != nil {
		return f.createErr
	}
	cp := *g
	f.rows[g.ID] = &cp
	return f.err
}
func (f *fakeGroupStore) GetByID(id uuid.UUID) (*models.ServiceGroup, error) {
	if r, ok := f.rows[id]; ok {
		cp := *r
		return &cp, nil
	}
	return nil, gorm.ErrRecordNotFound
}
func (f *fakeGroupStore) Update(g *models.ServiceGroup) error {
	cp := *g
	f.rows[g.ID] = &cp
	f.updated = &cp
	return f.err
}
func (f *fakeGroupStore) UpdateWithCascade(g *models.ServiceGroup, cascade func(tx *gorm.DB, groupID, newOrgID uuid.UUID) error) error {
	f.cascaded = true
	return f.Update(g)
}
func (f *fakeGroupStore) Delete(id uuid.UUID) error {
	delete(f.rows, id)
	return nil
}
func (f *fakeGroupStore) DeleteTx(tx *gorm.DB, id uuid.UUID) error { return f.Delete(id) }

// Tx 镜像真实事务语义：fn 失败时回滚到进入前的快照，否则 fake 会掩盖
// 「子步骤失败但行已删」这类缺陷。
func (f *fakeGroupStore) Tx(fn func(tx *gorm.DB) error) error {
	snapshot := make(map[uuid.UUID]*models.ServiceGroup, len(f.rows))
	for k, v := range f.rows {
		cp := *v
		snapshot[k] = &cp
	}
	if err := fn(&gorm.DB{}); err != nil {
		f.rows = snapshot
		return err
	}
	return nil
}
func (f *fakeGroupStore) GetByName(orgID uuid.UUID, name string) (*models.ServiceGroup, error) {
	for _, r := range f.rows {
		if r.OrgID == orgID && r.Name == name {
			cp := *r
			return &cp, nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}
func (f *fakeGroupStore) FindByOrg(orgID uuid.UUID) ([]models.ServiceGroup, error) {
	var out []models.ServiceGroup
	for _, r := range f.rows {
		if r.OrgID == orgID {
			out = append(out, *r)
		}
	}
	return out, nil
}
func (f *fakeGroupStore) ListVisible(orgIDs []uuid.UUID) ([]models.ServiceGroup, error) {
	var out []models.ServiceGroup
	if orgIDs != nil && len(orgIDs) == 0 {
		return out, nil
	}
	for _, r := range f.rows {
		if orgIDs == nil {
			out = append(out, *r)
			continue
		}
		for _, id := range orgIDs {
			if id == r.OrgID {
				out = append(out, *r)
				break
			}
		}
	}
	return out, nil
}
func (f *fakeGroupStore) ListServiceNames(id uuid.UUID, limit int) ([]string, int64, error) {
	all := f.services[id]
	n := all
	if len(n) > limit {
		n = n[:limit]
	}
	return n, int64(len(all)), nil
}
func (f *fakeGroupStore) CountVariableGroups(id uuid.UUID) (int64, error) {
	return f.varGroups[id], nil
}

type fakeOrgExists struct{ ok bool }

func (f *fakeOrgExists) Exists(uuid.UUID) (bool, error) { return f.ok, nil }

func apiCode(t *testing.T, err error) int {
	t.Helper()
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("want *common.APIError, got %T (%v)", err, err)
	}
	return ae.Code
}

func TestGroupCreate_RejectsUnknownOrg(t *testing.T) {
	svc := NewGroupService(newFakeGroupStore(), &fakeOrgExists{ok: false})
	_, err := svc.Create(&CreateInput{Name: "g", OrgID: uuid.NewString()})
	if code := apiCode(t, err); code != http.StatusNotFound {
		t.Fatalf("want 404 for unknown org, got %d", code)
	}
}

func TestGroupCreate_RejectsDuplicateNameInOrg(t *testing.T) {
	org := uuid.New()
	store := newFakeGroupStore()
	svc := NewGroupService(store, &fakeOrgExists{ok: true})
	if _, err := svc.Create(&CreateInput{Name: "core", OrgID: org.String()}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	_, err := svc.Create(&CreateInput{Name: "core", OrgID: org.String()})
	if code := apiCode(t, err); code != http.StatusConflict {
		t.Fatalf("want 409 for duplicate name in org, got %d", code)
	}
	ae := err.(*common.APIError)
	if len(ae.Reasons) == 0 {
		t.Fatal("duplicate-name rejection must carry a reasons entry")
	}
}

func TestGroupDelete_RefusesWhileServicesRemain(t *testing.T) {
	org := uuid.New()
	store := newFakeGroupStore()
	svc := NewGroupService(store, &fakeOrgExists{ok: true})
	g, err := svc.Create(&CreateInput{Name: "core", OrgID: org.String()})
	if err != nil {
		t.Fatal(err)
	}
	store.services[g.ID] = []string{"svc-a", "svc-b"}
	err = svc.Delete(g.ID)
	if code := apiCode(t, err); code != http.StatusConflict {
		t.Fatalf("want 409 while services remain, got %d", code)
	}
	ae := err.(*common.APIError)
	if len(ae.Reasons) != 1 || !contains(ae.Reasons[0], "svc-a") {
		t.Fatalf("reasons must list the blocking services, got %v", ae.Reasons)
	}
	// once empty, delete passes
	store.services[g.ID] = nil
	if err := svc.Delete(g.ID); err != nil {
		t.Fatalf("empty group must be deletable, got %v", err)
	}
}

func TestGroupUpdate_OrgChangeTriggersCascade(t *testing.T) {
	orgA, orgB := uuid.New(), uuid.New()
	store := newFakeGroupStore()
	svc := NewGroupService(store, &fakeOrgExists{ok: true}).WithOrgCascade(func(tx *gorm.DB, g, n uuid.UUID) error { return nil })
	g, err := svc.Create(&CreateInput{Name: "core", OrgID: orgA.String()})
	if err != nil {
		t.Fatal(err)
	}
	newOrg := orgB.String()
	if _, err := svc.Update(g.ID, &UpdateInput{OrgID: &newOrg}); err != nil {
		t.Fatalf("org change: %v", err)
	}
	if !store.cascaded {
		t.Fatal("an org change must run the denormalized-org cascade")
	}
	if got := store.rows[g.ID].OrgID; got != orgB {
		t.Fatalf("org must be %s, got %s", orgB, got)
	}
}

func TestGroupUpdate_AbsentKeysAreKept(t *testing.T) {
	org := uuid.New()
	store := newFakeGroupStore()
	svc := NewGroupService(store, &fakeOrgExists{ok: true})
	g, err := svc.Create(&CreateInput{Name: "core", OrgID: org.String(), Description: "d1"})
	if err != nil {
		t.Fatal(err)
	}
	name := "core-renamed"
	if _, err := svc.Update(g.ID, &UpdateInput{Name: &name}); err != nil {
		t.Fatal(err)
	}
	got := store.rows[g.ID]
	if got.Name != "core-renamed" || got.Description != "d1" || got.OrgID != org {
		t.Fatalf("partial PUT must keep absent keys, got %+v", got)
	}
	if store.cascaded {
		t.Fatal("no org change → no cascade")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

// 服务下已清空但变量组仍在 → 409，且不删行。
func TestGroupDelete_RefusesWhileVariableGroupsRemain(t *testing.T) {
	st := newFakeGroupStore()
	st.varGroups[uuid.Nil] = 0
	g := &models.ServiceGroup{OrgID: uuid.New(), Name: "g"}
	if _, err := NewGroupService(st, nil).Create(&CreateInput{Name: "g", OrgID: g.OrgID.String()}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	var id uuid.UUID
	for k := range st.rows {
		id = k
	}
	st.varGroups[id] = 2
	err := NewGroupService(st, nil).Delete(id)
	if code := apiCode(t, err); code != http.StatusConflict {
		t.Fatalf("want 409 while variable groups remain, got %d", code)
	}
	if _, still := st.rows[id]; !still {
		t.Fatalf("group row removed despite variable groups")
	}
}

// 查重已过但 Create 撞唯一索引（并发）→ 409 而非 500。
func TestGroupCreate_UniqueViolationMapsTo409(t *testing.T) {
	st := newFakeGroupStore()
	st.createErr = errors.New("ERROR: duplicate key value violates unique constraint \"idx_service_groups_org_name\" (SQLSTATE 23505)")
	svc := NewGroupService(st, nil)
	_, err := svc.Create(&CreateInput{Name: "g", OrgID: uuid.NewString()})
	if code := apiCode(t, err); code != http.StatusConflict {
		t.Fatalf("want 409 on unique violation, got %d", code)
	}
}

// 服务群删除必须把它的管理员授权行一并清掉，且与删行在同一事务。
func TestGroupDelete_ClearsGroupAdminBindings(t *testing.T) {
	st := newFakeGroupStore()
	cleaned := map[uuid.UUID]bool{}
	svc := NewGroupService(st, nil).WithBindingCleanup(func(tx *gorm.DB, id uuid.UUID) error {
		cleaned[id] = true
		return nil
	})
	g, err := svc.Create(&CreateInput{Name: "g", OrgID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(g.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if !cleaned[g.ID] {
		t.Fatal("group delete must run the binding cleanup for the group id")
	}
	if _, still := st.rows[g.ID]; still {
		t.Fatal("group row must be removed")
	}
}

// 授权行清理失败 → 整个删除回滚，服务群行保留。
func TestGroupDelete_BindingCleanupFailureRollsBack(t *testing.T) {
	st := newFakeGroupStore()
	svc := NewGroupService(st, nil).WithBindingCleanup(func(tx *gorm.DB, id uuid.UUID) error {
		return errors.New("boom")
	})
	g, err := svc.Create(&CreateInput{Name: "g", OrgID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(g.ID); err == nil {
		t.Fatal("a failing binding cleanup must fail the delete")
	}
	if _, still := st.rows[g.ID]; !still {
		t.Fatal("group row removed despite cleanup failure")
	}
}

// 删行前仍要复核服务数：Limit 之后的总数由同一条查询带出，文案里的
// 「仍有 N 个」与列出的名字来自同一快照。
func TestGroupDelete_RefusalCountsAllServices(t *testing.T) {
	st := newFakeGroupStore()
	svc := NewGroupService(st, nil)
	g, err := svc.Create(&CreateInput{Name: "g", OrgID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	st.services[g.ID] = []string{"s1", "s2", "s3", "s4", "s5", "s6"}
	err = svc.Delete(g.ID)
	if code := apiCode(t, err); code != http.StatusConflict {
		t.Fatalf("want 409, got %d", code)
	}
	ae := err.(*common.APIError)
	if len(ae.Reasons) != 1 || !contains(ae.Reasons[0], "6 个") {
		t.Fatalf("refusal must count every live service, got %v", ae.Reasons)
	}
}
