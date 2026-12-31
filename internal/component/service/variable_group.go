package service

import (
	"encoding/json"
	"net/http"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
)

// VariableGroupService manages org-scoped shared variable groups and their
// component bindings (ui-12 §5.3, N-26), and exposes the trigger-time
// resolver that flattens a component's bound groups into params.
type VariableGroupService struct {
	repo *repository.VariableGroupRepository
}

func NewVariableGroupService(repo *repository.VariableGroupRepository) *VariableGroupService {
	return &VariableGroupService{repo: repo}
}

// Create persists a new group after checking the owning service group exists
// and the name is free inside it (the (service_group_id, name) unique index
// is the database-side backstop; this is the readable 409 in front of it).
func (s *VariableGroupService) Create(row *models.VariableGroup, by string) error {
	if row.Name == "" {
		return common.DomainError(common.KindComponent, http.StatusBadRequest, 1, "name is required")
	}
	ok, err := s.repo.ServiceGroupExists(row.ServiceGroupID)
	if err != nil {
		return err
	}
	if !ok {
		return common.DomainError(common.KindComponent, http.StatusNotFound, 2, "serviceGroupId does not exist")
	}
	row.CreatedBy = by
	if err := s.repo.Create(row); err != nil {
		if common.IsUniqueViolation(err) {
			return common.DomainError(common.KindComponent, http.StatusConflict, 3,
				"variable group name already exists in this service group")
		}
		return err
	}
	return nil
}

// Update overwrites only the submitted keys (name / description / variables).
// serviceGroupId is not writable: moving a group to another service group is
// a cross-org operation that needs its own endpoint with target-group
// liveness and parent-admin checks. An empty submitted name is rejected.
func (s *VariableGroupService) Update(id uuid.UUID, in *models.VariableGroup, present map[string]json.RawMessage) error {
	cur, err := s.repo.Get(id)
	if err != nil {
		return err
	}
	if _, ok := present["name"]; ok && in.Name == "" {
		return common.DomainError(common.KindComponent, http.StatusBadRequest, 1, "name is required")
	}
	if _, ok := present["name"]; ok {
		cur.Name = in.Name
	}
	if _, ok := present["description"]; ok {
		cur.Description = in.Description
	}
	if _, ok := present["variables"]; ok {
		cur.Variables = in.Variables
	}
	return s.repo.Update(cur)
}

// ListByServiceGroup lists the shared groups owned by a service group.
func (s *VariableGroupService) ListByServiceGroup(groupID uuid.UUID) ([]models.VariableGroup, error) {
	return s.repo.ListByServiceGroup(groupID)
}

// ServiceGroupIDOf derives the service group a component's variable groups
// belong to. The console calls this instead of asking the user to pick an org.
func (s *VariableGroupService) ServiceGroupIDOf(componentID uuid.UUID) (uuid.UUID, error) {
	return s.repo.ServiceGroupIDOf(componentID)
}

func (s *VariableGroupService) Get(id uuid.UUID) (*models.VariableGroup, error) {
	return s.repo.Get(id)
}

// Delete removes the group and its bindings atomically (repository-level).
func (s *VariableGroupService) Delete(id uuid.UUID) error {
	return s.repo.Delete(id)
}

func (s *VariableGroupService) ListBindings(componentID uuid.UUID) ([]models.ComponentVariableGroupBinding, error) {
	return s.repo.ListBindings(componentID)
}

func (s *VariableGroupService) Bind(componentID, groupID uuid.UUID, priority int, by string) error {
	return s.repo.CreateBinding(&models.ComponentVariableGroupBinding{
		ComponentID: componentID,
		GroupID:     groupID,
		Priority:    priority,
		CreatedBy:   by,
	})
}

func (s *VariableGroupService) Unbind(bindingID uuid.UUID) error {
	return s.repo.DeleteBinding(bindingID)
}

// ComponentGroupParams flattens the component's bound groups (ascending
// priority, later wins on duplicate keys) into trigger-time params. Pure
// pass-through over GroupVariableParams so the resolver is unit-testable at
// the model layer.
func (s *VariableGroupService) ComponentGroupParams(componentID uuid.UUID) ([]models.VariableEntry, error) {
	groups, err := s.repo.ListBoundGroups(componentID)
	if err != nil {
		return nil, err
	}
	flat := models.GroupVariableParams(groups)
	out := make([]models.VariableEntry, 0, len(flat))
	for _, f := range flat {
		out = append(out, models.VariableEntry{Key: f.Name, Value: f.Value})
	}
	return out, nil
}
