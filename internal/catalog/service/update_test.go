package service

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// fakeUpdateStore 记录 Update 落库的行，供断言「只覆盖提交键、serviceGroupId 不可改」。
type fakeUpdateStore struct {
	cur  *models.Service
	got  *models.Service
	fail error
}

func (f *fakeUpdateStore) Create(*models.Service) error { return nil }
func (f *fakeUpdateStore) GetByID(id uuid.UUID) (*models.Service, error) {
	if f.cur != nil && f.cur.ID == id {
		c := *f.cur
		return &c, nil
	}
	return nil, gorm.ErrRecordNotFound
}
func (f *fakeUpdateStore) Update(s *models.Service) error {
	c := *s
	f.got = &c
	return f.fail
}
func (f *fakeUpdateStore) Delete(uuid.UUID) error { return nil }
func (f *fakeUpdateStore) FindByServiceGroupID(uuid.UUID, common.Pagination) ([]models.Service, int64, error) {
	return nil, 0, nil
}
func (f *fakeUpdateStore) FindByOrg(uuid.UUID, common.Pagination) ([]models.Service, int64, error) {
	return nil, 0, nil
}
func (f *fakeUpdateStore) ListVisible([]uuid.UUID, common.Pagination) ([]models.Service, int64, error) {
	return nil, 0, nil
}
func (f *fakeUpdateStore) OrgID(uuid.UUID) (uuid.UUID, error) { return uuid.Nil, nil }

func presentOf(body string) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal([]byte(body), &m)
	return m
}

// partial PUT 只带 description：name / ownerTeam / serviceGroupId 全部保留现值。
func TestUpdate_PartialPUTKeepsOmitted(t *testing.T) {
	cur := &models.Service{
		Base:           common.Base{ID: uuid.New()},
		ServiceGroupID: uuid.New(),
		Key:            "order",
		Name:           "订单服务",
		Description:    "旧描述",
		OwnerTeam:      "platform",
	}
	st := &fakeUpdateStore{cur: cur}
	svc := NewCatalog(st, nil, nil)

	in := &models.Service{Description: "新描述"}
	if err := svc.Update(cur.ID, in, presentOf(`{"description":"新描述"}`)); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if st.got.Name != "订单服务" || st.got.OwnerTeam != "platform" || st.got.ServiceGroupID != cur.ServiceGroupID {
		t.Fatalf("omitted keys overwritten: %+v", st.got)
	}
	if st.got.Description != "新描述" {
		t.Fatalf("description not applied: %+v", st.got)
	}
}

// 带了 serviceGroupId 也不生效：PUT 不是迁移服务的入口。
func TestUpdate_ServiceGroupIDNotWritable(t *testing.T) {
	cur := &models.Service{Base: common.Base{ID: uuid.New()}, ServiceGroupID: uuid.New(), Key: "order", Name: "订单服务"}
	st := &fakeUpdateStore{cur: cur}
	svc := NewCatalog(st, nil, nil)

	other := uuid.New()
	in := &models.Service{ServiceGroupID: other}
	if err := svc.Update(cur.ID, in, presentOf(`{"serviceGroupId":"`+other.String()+`"}`)); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if st.got.ServiceGroupID != cur.ServiceGroupID {
		t.Fatalf("serviceGroupId changed via PUT: %s", st.got.ServiceGroupID)
	}
}

// 提交空 name → 400。
func TestUpdate_EmptyNameRejected(t *testing.T) {
	cur := &models.Service{Base: common.Base{ID: uuid.New()}, ServiceGroupID: uuid.New(), Key: "order", Name: "订单服务"}
	st := &fakeUpdateStore{cur: cur}
	svc := NewCatalog(st, nil, nil)

	err := svc.Update(cur.ID, &models.Service{}, presentOf(`{"name":""}`))
	if code := apiCode(t, err); code != http.StatusBadRequest {
		t.Fatalf("want 400 for empty name, got %d", code)
	}
	if st.got != nil {
		t.Fatalf("Update must not persist on rejection")
	}
}
