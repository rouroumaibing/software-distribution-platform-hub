package service

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// 覆盖附 A N-9 的 `GET /orgs/:id/services`（服务树页懒加载的跨服务群端点）
// 与 `GET /services` 的可见域列表。
// 两件事必须钉住：① 组织 id 原样透传到仓储（归属经 service_groups JOIN
// 在仓储层解析）；② 可见域语义 nil = 全量、非 nil = IN 过滤，原样透传。

type fakeListingStore struct {
	gotOrgID  uuid.UUID
	gotPaging common.Pagination
	gotScope  []uuid.UUID
	items     []models.Service
	total     int64
	err       error
}

func (f *fakeListingStore) Create(*models.Service) error { return nil }
func (f *fakeListingStore) GetByID(uuid.UUID) (*models.Service, error) {
	return nil, gorm.ErrRecordNotFound
}
func (f *fakeListingStore) Update(*models.Service) error { return nil }
func (f *fakeListingStore) Delete(uuid.UUID) error       { return nil }

func (f *fakeListingStore) FindByServiceGroupID(uuid.UUID, common.Pagination) ([]models.Service, int64, error) {
	return nil, 0, nil
}

func (f *fakeListingStore) FindByOrg(orgID uuid.UUID, p common.Pagination) ([]models.Service, int64, error) {
	f.gotOrgID = orgID
	f.gotPaging = p
	return f.items, f.total, f.err
}

func (f *fakeListingStore) ListVisible(orgIDs []uuid.UUID, p common.Pagination) ([]models.Service, int64, error) {
	f.gotScope = orgIDs
	f.gotPaging = p
	return f.items, f.total, f.err
}

func (f *fakeListingStore) OrgID(uuid.UUID) (uuid.UUID, error) { return uuid.Nil, nil }

func TestListByOrg_ForwardsOrgToRepository(t *testing.T) {
	orgID := uuid.New()
	store := &fakeListingStore{
		items: []models.Service{{Key: "user-center", Name: "用户中心"}},
		total: 1,
	}
	svc := NewCatalog(store, nil, nil)

	items, total, err := svc.ListByOrg(orgID, common.Pagination{Page: 1, PageSize: 50})
	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if store.gotOrgID != orgID {
		t.Fatalf("repo got org %s, want %s", store.gotOrgID, orgID)
	}
	if store.gotPaging.PageSize != 50 {
		t.Fatalf("pagination must be forwarded verbatim, got %+v", store.gotPaging)
	}
	if total != 1 || len(items) != 1 || items[0].Key != "user-center" {
		t.Fatalf("unexpected listing result: total=%d items=%+v", total, items)
	}
}

func TestListVisible_ForwardsScopeVerbatim(t *testing.T) {
	store := &fakeListingStore{}
	svc := NewCatalog(store, nil, nil)
	ids := []uuid.UUID{uuid.New(), uuid.New()}

	if _, _, err := svc.ListVisible(ids, common.Pagination{Page: 1, PageSize: 20}); err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if len(store.gotScope) != 2 || store.gotScope[0] != ids[0] || store.gotScope[1] != ids[1] {
		t.Fatalf("scope must be forwarded verbatim, got %v", store.gotScope)
	}
	// nil = all must stay nil (not an empty slice) so the repo can tell
	// "unfiltered" apart from "no membership".
	if _, _, err := svc.ListVisible(nil, common.Pagination{Page: 1, PageSize: 20}); err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if store.gotScope != nil {
		t.Fatalf("nil scope must be forwarded as nil, got %v", store.gotScope)
	}
}
