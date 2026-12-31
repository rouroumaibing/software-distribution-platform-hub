package service

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// fakeServiceBindingStore mirrors the SQL contract of
// ServiceRoleBindingRepository for the branch logic under test: group rows
// match by KC id only, expired rows never appear, resource_type is part of
// the key.
type fakeServiceBindingStore struct {
	rows      []models.ServiceRoleBinding
	groupHits map[uuid.UUID]bool // group ids with a grant for the subject
	err       error
}

func (f *fakeServiceBindingStore) Create(b *models.ServiceRoleBinding) error { return nil }
func (f *fakeServiceBindingStore) Get(id uuid.UUID) (*models.ServiceRoleBinding, error) {
	for i := range f.rows {
		if f.rows[i].ID == id {
			return &f.rows[i], nil
		}
	}
	return nil, errors.New("not found")
}
func (f *fakeServiceBindingStore) Delete(uuid.UUID) error { return nil }
func (f *fakeServiceBindingStore) ListByResource(resourceType string, resourceID uuid.UUID) ([]models.ServiceRoleBinding, error) {
	var out []models.ServiceRoleBinding
	for _, r := range f.rows {
		if r.ResourceType == resourceType && r.ResourceID == resourceID {
			out = append(out, r)
		}
	}
	return out, f.err
}
func (f *fakeServiceBindingStore) ListMatching(resourceType string, resourceID uuid.UUID, subject string, groups []string) ([]models.ServiceRoleBinding, error) {
	var out []models.ServiceRoleBinding
	for _, r := range f.rows {
		if r.ResourceType != resourceType || r.ResourceID != resourceID {
			continue
		}
		if r.SubjectType == "user" && r.SubjectID == subject {
			out = append(out, r)
		}
		if r.SubjectType == "group" {
			for _, g := range groups {
				if g == r.SubjectKCID {
					out = append(out, r)
				}
			}
		}
	}
	return out, f.err
}
func (f *fakeServiceBindingStore) HasAnyOnGroups(groupIDs []uuid.UUID, subject string, groups []string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	for _, g := range groupIDs {
		if f.groupHits[g] {
			return true, nil
		}
	}
	return false, nil
}

type fakeParents struct {
	orgOfGroup     uuid.UUID
	groupOfService uuid.UUID
	orgOfService   uuid.UUID
	err            error
}

func (f *fakeParents) OrgOfGroup(uuid.UUID) (uuid.UUID, error)     { return f.orgOfGroup, f.err }
func (f *fakeParents) GroupOfService(uuid.UUID) (uuid.UUID, error) { return f.groupOfService, f.err }
func (f *fakeParents) OrgOfService(uuid.UUID) (uuid.UUID, error)   { return f.orgOfService, f.err }

const (
	sub   = "user-1"
	grpID = "kc-group-1"
)

func TestIsParentAdmin_OrgBranch(t *testing.T) {
	orgA, orgB := uuid.New(), uuid.New()
	svc := NewServiceBindingService(&fakeServiceBindingStore{}, nil, nil)
	ok, _ := svc.IsParentAdmin(string(ParentOrg), orgA, sub, nil, []uuid.UUID{orgB})
	if ok {
		t.Fatal("subject is not an admin of orgA")
	}
	ok, _ = svc.IsParentAdmin(string(ParentOrg), orgA, sub, nil, []uuid.UUID{orgA})
	if !ok {
		t.Fatal("subject admins orgA")
	}
}

func TestIsParentAdmin_GroupBranch(t *testing.T) {
	org, group := uuid.New(), uuid.New()
	// ① org admin of the group's org
	svc := NewServiceBindingService(&fakeServiceBindingStore{}, &fakeParents{orgOfGroup: org}, nil)
	ok, _ := svc.IsParentAdmin(string(ParentGroup), group, sub, nil, []uuid.UUID{org})
	if !ok {
		t.Fatal("org admin must pass")
	}
	// ② group grant (not org admin)
	store := &fakeServiceBindingStore{groupHits: map[uuid.UUID]bool{group: true}}
	svc = NewServiceBindingService(store, &fakeParents{orgOfGroup: org}, nil)
	ok, _ = svc.IsParentAdmin(string(ParentGroup), group, sub, nil, nil)
	if !ok {
		t.Fatal("group admin must pass")
	}
	// ③ neither
	svc = NewServiceBindingService(&fakeServiceBindingStore{}, &fakeParents{orgOfGroup: org}, nil)
	ok, _ = svc.IsParentAdmin(string(ParentGroup), group, sub, nil, nil)
	if ok {
		t.Fatal("no grant, no org admin → false")
	}
}

func TestIsParentAdmin_ServiceBranch(t *testing.T) {
	org, group, svcID := uuid.New(), uuid.New(), uuid.New()
	parents := &fakeParents{orgOfService: org, groupOfService: group}
	// ① org admin
	svc := NewServiceBindingService(&fakeServiceBindingStore{}, nil, parents)
	if ok, _ := svc.IsParentAdmin(string(ParentService), svcID, sub, nil, []uuid.UUID{org}); !ok {
		t.Fatal("org admin must pass")
	}
	// ② group admin
	store := &fakeServiceBindingStore{groupHits: map[uuid.UUID]bool{group: true}}
	svc = NewServiceBindingService(store, nil, parents)
	if ok, _ := svc.IsParentAdmin(string(ParentService), svcID, sub, nil, nil); !ok {
		t.Fatal("group admin must pass on a service under the group")
	}
	// ③ service admin (user row)
	store = &fakeServiceBindingStore{rows: []models.ServiceRoleBinding{{
		ResourceType: models.ServiceBindingService, ResourceID: svcID, SubjectType: "user", SubjectID: sub,
	}}}
	svc = NewServiceBindingService(store, nil, parents)
	if ok, _ := svc.IsParentAdmin(string(ParentService), svcID, sub, nil, nil); !ok {
		t.Fatal("service admin must pass")
	}
	// ④ group grant matches by KC id, not path
	store = &fakeServiceBindingStore{rows: []models.ServiceRoleBinding{{
		ResourceType: models.ServiceBindingService, ResourceID: svcID, SubjectType: "group", SubjectID: "/team-a", SubjectKCID: grpID,
	}}}
	svc = NewServiceBindingService(store, nil, parents)
	if ok, _ := svc.IsParentAdmin(string(ParentService), svcID, sub, []string{grpID}, nil); !ok {
		t.Fatal("group grant must match by KC id")
	}
	if ok, _ := svc.IsParentAdmin(string(ParentService), svcID, sub, []string{"/team-a"}, nil); ok {
		t.Fatal("group grant must NOT match by display path")
	}
	// ⑤ nothing
	svc = NewServiceBindingService(&fakeServiceBindingStore{}, nil, parents)
	if ok, _ := svc.IsParentAdmin(string(ParentService), svcID, sub, nil, nil); ok {
		t.Fatal("no grant → false")
	}
}
