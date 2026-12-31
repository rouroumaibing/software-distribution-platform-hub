package service

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// D-02：POST /services 必须拒绝不存在的 serviceGroupId，不能让悬挂引用入库。

type createStore struct {
	createCalled bool
}

func (s *createStore) Create(*models.Service) error { s.createCalled = true; return nil }
func (s *createStore) GetByID(uuid.UUID) (*models.Service, error) {
	return nil, gorm.ErrRecordNotFound
}
func (s *createStore) Update(*models.Service) error { return nil }
func (s *createStore) Delete(uuid.UUID) error       { return nil }
func (s *createStore) FindByServiceGroupID(uuid.UUID, common.Pagination) ([]models.Service, int64, error) {
	return nil, 0, nil
}
func (s *createStore) FindByOrg(uuid.UUID, common.Pagination) ([]models.Service, int64, error) {
	return nil, 0, nil
}
func (s *createStore) ListVisible([]uuid.UUID, common.Pagination) ([]models.Service, int64, error) {
	return nil, 0, nil
}
func (s *createStore) OrgID(uuid.UUID) (uuid.UUID, error) { return uuid.Nil, nil }

type createGroupLookup struct {
	exists bool
	err    error
}

func (l *createGroupLookup) GroupExists(groupID uuid.UUID) (bool, error) {
	return l.exists, l.err
}

func TestCreate_RejectsUnknownServiceGroup(t *testing.T) {
	store := &createStore{}
	svc := NewCatalog(store, nil, &createGroupLookup{exists: false})

	err := svc.Create(&models.Service{ServiceGroupID: uuid.New(), Key: "svc-x", Name: "Svc X"})
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("want *common.APIError, got %T (%v)", err, err)
	}
	if ae.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for dangling serviceGroupId, got %d", ae.Code)
	}
	if store.createCalled {
		t.Fatalf("repo.Create must not run when the referenced service group is missing")
	}
}

func TestCreate_AcceptsLiveServiceGroup(t *testing.T) {
	store := &createStore{}
	svc := NewCatalog(store, nil, &createGroupLookup{exists: true})

	if err := svc.Create(&models.Service{ServiceGroupID: uuid.New(), Key: "svc-y", Name: "Svc Y"}); err != nil {
		t.Fatalf("want success for a live service group, got %v", err)
	}
	if !store.createCalled {
		t.Fatalf("repo.Create must run once the group exists")
	}
}

func TestCreate_RejectsMissingServiceGroupID(t *testing.T) {
	svc := NewCatalog(&createStore{}, nil, &createGroupLookup{exists: true})
	err := svc.Create(&models.Service{Key: "svc-z", Name: "Svc Z"})
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("want *common.APIError, got %T (%v)", err, err)
	}
	if ae.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for empty serviceGroupId, got %d", ae.Code)
	}
}
