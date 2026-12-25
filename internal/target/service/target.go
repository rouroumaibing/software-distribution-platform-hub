package service

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	credmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/repository"
)

// CredentialTypeLookup resolves a credential's type by id. nil (unwired,
// unit tests) skips the type-consistency check; a lookup that returns an
// error fails the write — an unreadable credential must not be attached.
type CredentialTypeLookup func(id uuid.UUID) (string, error)

// credentialTypesForAccessMode lists the credential types that may back each
// access mode. A target whose credentialRef points at a type outside this set
// is accepted by validateAccessMode (it only checks non-empty) but can never
// be used: the exec connector decrypts the credential and tries to interpret
// it as the access mode's format (console#29 / hub#111).
var credentialTypesForAccessMode = map[string]map[string]bool{
	models.TargetAccessModeKubeconfig: {credmodels.CredTypeKubeconfig: true},
	models.TargetAccessModeSSH:        {credmodels.CredTypeSSHKey: true, credmodels.CredTypeSSHPassword: true},
}

// TargetService satisfies common.CRUDService[models.Target].
type TargetService struct {
	repo       *repository.TargetRepository
	credTypeOf CredentialTypeLookup
}

// NewTargetService wires the target store. credTypeOf may be nil.
func NewTargetService(repo *repository.TargetRepository, credTypeOf CredentialTypeLookup) *TargetService {
	return &TargetService{repo: repo, credTypeOf: credTypeOf}
}

func (s *TargetService) Create(tg *models.Target) error {
	if err := validateAccessMode(tg); err != nil {
		return err
	}
	if err := s.validateCredentialType(tg); err != nil {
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
	// zero values over the stored ones. Restoring them from the stored row
	// keeps the whole save server-authoritative.
	tg.Status = existing.Status
	if err := validateAccessMode(tg); err != nil {
		return err
	}
	if err := s.validateCredentialType(tg); err != nil {
		return err
	}
	return s.repo.Update(tg)
}

// validateCredentialType rejects a target whose credentialRef points at a
// credential type that cannot back the target's access mode (e.g. a kubeconfig
// credential on an ssh target). Skipped when no lookup is wired or the
// credentialRef is not a UUID (validateAccessMode already required non-empty;
// a non-UUID ref is caught by the credential store on use).
func (s *TargetService) validateCredentialType(tg *models.Target) error {
	if s.credTypeOf == nil || tg.CredentialRef == nil {
		return nil
	}
	id, err := uuid.Parse(*tg.CredentialRef)
	if err != nil {
		return nil
	}
	credType, err := s.credTypeOf(id)
	if err != nil {
		// A deleted credential is a client-side fact: say so, because the
		// caller is otherwise stuck retrying an update that can never succeed
		// without knowing which field to change. Any other lookup failure is a
		// server-side problem and must not be reported as a bad request.
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return common.ErrBadRequest.WithError(
				fmt.Errorf("credentialRef %q points at a credential that no longer exists; choose another credential", *tg.CredentialRef))
		}
		return common.ErrInternal.WithError(
			fmt.Errorf("read credential %s: %w", *tg.CredentialRef, err))
	}
	allowed := credentialTypesForAccessMode[tg.AccessMode]
	if !allowed[credType] {
		return common.ErrBadRequest.WithError(
			fmt.Errorf("access_mode %q cannot use a %q credential (want %s)",
				tg.AccessMode, credType, strings.Join(sortedKeys(allowed), " | ")))
	}
	return nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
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
