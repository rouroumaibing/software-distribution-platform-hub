package service

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
)

// stubOrgStore records whether Delete reached persistence. The service-layer
// guard must reject the default org BEFORE calling Delete (绕开 handler 直接调
// service 也挡得住), so "不碰 repo" is part of the assertion, not just the error.
type stubOrgStore struct {
	org     *models.Org
	getErr  error
	deleted []uuid.UUID
}

func (s *stubOrgStore) Create(*models.Org) error { return nil }
func (s *stubOrgStore) GetByID(uuid.UUID) (*models.Org, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.org, nil
}
func (s *stubOrgStore) List(common.Pagination, ...func(*gorm.DB) *gorm.DB) ([]models.Org, int64, error) {
	return nil, 0, nil
}
func (s *stubOrgStore) Update(*models.Org) error { return nil }
func (s *stubOrgStore) Delete(id uuid.UUID) error {
	s.deleted = append(s.deleted, id)
	return nil
}

func TestOrgDelete_DefaultOrgImmutable(t *testing.T) {
	def := models.DefaultOrg()
	def.ID = uuid.New()
	store := &stubOrgStore{org: def}
	svc := NewOrgService(store, nil)

	err := svc.Delete(def.ID)
	if err == nil {
		t.Fatal("默认组织删除应被拒绝，实际 nil")
	}
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("期望 *common.APIError，实际 %T: %v", err, err)
	}
	if ae.Code != 403 || ae.ErrorCode != "ERR.03403001" {
		t.Fatalf("错误 = %d/%s，期望 403/ERR.03403001", ae.Code, ae.ErrorCode)
	}
	if len(store.deleted) != 0 {
		t.Fatalf("默认组织被拒绝却仍调用了 repo.Delete")
	}
}

func TestOrgDelete_CustomOrgAllowed(t *testing.T) {
	custom := &models.Org{Name: "研发中心", Slug: "rnd-center"}
	custom.ID = uuid.New()
	store := &stubOrgStore{org: custom}
	svc := NewOrgService(store, nil)

	if err := svc.Delete(custom.ID); err != nil {
		t.Fatalf("自定义组织应可删除，实际 %v", err)
	}
	if len(store.deleted) != 1 || store.deleted[0] != custom.ID {
		t.Fatalf("repo.Delete 未按预期调用：%+v", store.deleted)
	}
}

func TestOrgDelete_MissingOrgMapsGetError(t *testing.T) {
	store := &stubOrgStore{getErr: common.NewAPIError(common.KindBase, 404, 1, "gone")}
	svc := NewOrgService(store, nil)

	if err := svc.Delete(uuid.New()); err == nil {
		t.Fatal("目标不存在应报错")
	}
	if len(store.deleted) != 0 {
		t.Fatalf("目标不存在却执行了删除")
	}
}

type stubGroupCounter struct {
	n   int64
	err error
}

func (s stubGroupCounter) CountByOrg(uuid.UUID) (int64, error) { return s.n, s.err }

// 组织下仍有服务群 → 409，且不碰 repo。
func TestOrgDelete_RefusesWhileServiceGroupsRemain(t *testing.T) {
	store := &stubOrgStore{org: &models.Org{Base: common.Base{ID: uuid.New()}, Name: "x", Slug: "x"}}
	svc := NewOrgService(store, nil).WithServiceGroupCounter(stubGroupCounter{n: 3})
	err := svc.Delete(store.org.ID)
	ae, ok := err.(*common.APIError)
	if !ok || ae.Code != http.StatusConflict {
		t.Fatalf("want 409 while service groups remain, got %v", err)
	}
	if len(store.deleted) != 0 {
		t.Fatalf("Delete reached persistence despite service groups")
	}
}

// 服务群已清空 → 放行删除。
func TestOrgDelete_PassesWhenNoServiceGroups(t *testing.T) {
	store := &stubOrgStore{org: &models.Org{Base: common.Base{ID: uuid.New()}, Name: "x", Slug: "x"}}
	svc := NewOrgService(store, nil).WithServiceGroupCounter(stubGroupCounter{n: 0})
	if err := svc.Delete(store.org.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(store.deleted) != 1 {
		t.Fatalf("Delete did not reach persistence")
	}
}
