package service

import (
	"fmt"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/repository"
)

// TargetService satisfies common.CRUDService[models.Target].
type TargetService struct {
	repo *repository.TargetRepository
}

func NewTargetService(repo *repository.TargetRepository) *TargetService {
	return &TargetService{repo: repo}
}

func (s *TargetService) Create(tg *models.Target) error {
	if err := validateAccessMode(tg); err != nil {
		return err
	}
	prepareNewTarget(tg)
	return s.repo.Create(tg)
}

// prepareNewTarget sets the server-owned columns a freshly registered target
// starts with. A new target is dispatchable: there is no agent channel in the
// exec model, so nothing later flips a target to online — liveness is the
// operator-managed status field (see run/service.targetDispatchable), and
// the act of registering the target is the operator's statement that it is
// reachable. The column default ("offline") only covers rows inserted outside
// this path.
func prepareNewTarget(tg *models.Target) {
	tg.Status = models.TargetStatusOnline
}
func (s *TargetService) Get(id uuid.UUID) (*models.Target, error) { return s.repo.GetByID(id) }
func (s *TargetService) List(p common.Pagination) ([]models.Target, int64, error) {
	return s.repo.List(p)
}
func (s *TargetService) Update(id uuid.UUID, tg *models.Target) error {
	existing, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	tg.ID = id
	// Server-owned columns are outside the console's edit contract: a PUT
	// payload never carries them, so the row-wide save below would write their
	// zero values over the stored ones — wiping the stored liveness facts
	// (exec-reported version / heartbeat). Restoring them from the stored row
	// keeps the whole save server-authoritative.
	tg.Status = existing.Status
	tg.AgentVersion = existing.AgentVersion
	tg.LastHeartbeatAt = existing.LastHeartbeatAt
	if err := validateAccessMode(tg); err != nil {
		return err
	}
	return s.repo.Update(tg)
}

// validateAccessMode enforces the O-40 access-mode contract: accessMode is
// required (kubeconfig | ssh) and must carry a non-empty credentialRef — an
// opaque reference to the upstream credential store; its existence is
// verified there, not here. Returns a coded 400 so the HTTP layer maps it
// without a generic 500.
func validateAccessMode(tg *models.Target) error {
	switch tg.AccessMode {
	case models.TargetAccessModeKubeconfig, models.TargetAccessModeSSH:
	default:
		return common.ErrBadRequest.WithError(
			fmt.Errorf("invalid access_mode %q (want kubeconfig|ssh)", tg.AccessMode))
	}
	if tg.CredentialRef == nil || *tg.CredentialRef == "" {
		return common.ErrBadRequest.WithError(
			fmt.Errorf("access_mode %q requires credentialRef", tg.AccessMode))
	}
	return nil
}
func (s *TargetService) Delete(id uuid.UUID) error { return s.repo.Delete(id) }

// GetByName resolves a target by its unique Name. The lookup remains as a
// general-purpose query for name-based tooling.
func (s *TargetService) GetByName(name string) (*models.Target, error) {
	return s.repo.GetByName(name)
}
