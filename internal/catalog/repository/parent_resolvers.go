package repository

import (
	"github.com/google/uuid"
)

// GroupOrgResolver adapts ServiceGroupRepository to the permission package's
// one-method GroupOrgResolver interface (OrgOfGroup). Keeping the adapter
// here means permission never imports catalog models.
type GroupOrgResolver struct{ repo *ServiceGroupRepository }

func NewGroupOrgResolver(repo *ServiceGroupRepository) *GroupOrgResolver {
	return &GroupOrgResolver{repo: repo}
}

func (g *GroupOrgResolver) OrgOfGroup(groupID uuid.UUID) (uuid.UUID, error) {
	return g.repo.OrgID(groupID)
}

// ServiceParentResolver adapts ServiceRepository to the permission package's
// ServiceParentResolver interface (group and org of a service).
type ServiceParentResolver struct{ repo *ServiceRepository }

func NewServiceParentResolver(repo *ServiceRepository) *ServiceParentResolver {
	return &ServiceParentResolver{repo: repo}
}

func (s *ServiceParentResolver) GroupOfService(serviceID uuid.UUID) (uuid.UUID, error) {
	return s.repo.GroupID(serviceID)
}

func (s *ServiceParentResolver) OrgOfService(serviceID uuid.UUID) (uuid.UUID, error) {
	return s.repo.OrgID(serviceID)
}
