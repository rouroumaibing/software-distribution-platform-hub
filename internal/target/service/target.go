package service

import (
	"fmt"
	"time"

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
	return s.repo.Create(tg)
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
	// zero values over the stored ones — wiping the stored liveness facts and
	// legacy agent columns. Restoring them from the stored row keeps the whole
	// save server-authoritative.
	tg.Status = existing.Status
	tg.AgentVersion = existing.AgentVersion
	tg.AgentOS = existing.AgentOS
	tg.AgentArch = existing.AgentArch
	tg.AgentGoVersion = existing.AgentGoVersion
	tg.LastHeartbeatAt = existing.LastHeartbeatAt
	tg.EnrollToken = existing.EnrollToken
	tg.EnrollTokenExpireAt = existing.EnrollTokenExpireAt
	if err := validateAccessMode(tg); err != nil {
		return err
	}
	return s.repo.Update(tg)
}

// validateAccessMode enforces the O-40 access-mode contract: agent is the
// default and needs no credential; kubeconfig / ssh must carry a non-empty
// credentialRef (an opaque reference to the upstream credential store — its
// existence is verified there, not here). agent targets ignore credentialRef.
// Returns a coded 400 so the HTTP layer maps it without a generic 500.
func validateAccessMode(tg *models.Target) error {
	if tg.AccessMode == "" {
		tg.AccessMode = models.TargetAccessModeAgent
	}
	switch tg.AccessMode {
	case models.TargetAccessModeAgent, models.TargetAccessModeKubeconfig, models.TargetAccessModeSSH:
	default:
		return common.ErrBadRequest.WithError(
			fmt.Errorf("invalid access_mode %q (want agent|kubeconfig|ssh)", tg.AccessMode))
	}
	if tg.AccessMode == models.TargetAccessModeAgent {
		return nil
	}
	if tg.CredentialRef == nil || *tg.CredentialRef == "" {
		return common.ErrBadRequest.WithError(
			fmt.Errorf("access_mode %q requires credentialRef", tg.AccessMode))
	}
	return nil
}
func (s *TargetService) Delete(id uuid.UUID) error { return s.repo.Delete(id) }

// GetByName resolves a target by its unique Name. The gateway no longer maps
// runners onto targets by self-reported name (per-target credentials are the
// identity source, RUNNER-ENROLL-ONLY-2026-12-16); the lookup remains as a
// general-purpose query for name-based tooling.
func (s *TargetService) GetByName(name string) (*models.Target, error) {
	return s.repo.GetByName(name)
}

// Heartbeat is called by the gateway whenever a Runner Agent's connection
// is (re)established, or on each periodic keepalive — not a user-facing
// CRUD op, so it lives outside the standard Update() signature.
func (s *TargetService) Heartbeat(id uuid.UUID, online bool) error {
	tg, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	if online {
		tg.Status = models.TargetStatusOnline
	} else {
		tg.Status = models.TargetStatusOffline
	}
	now := time.Now()
	tg.LastHeartbeatAt = &now
	return s.repo.Update(tg)
}

// RecordAgentInfo persists the runner's self-reported identity
// (RUNNER-REFLUX-SPEC §5): agent_version / os / arch / go_version from the WS
// handshake frame plus last-seen. Not a user-facing CRUD op — gateway-only,
// like Heartbeat. A version change on an upgrade is how the hub reconciles
// the upgrade agent_ops row to its succeeded terminal state. os / arch /
// goVersion are runtime facts probed by the runner binary; they are display
// data, never user-editable, and only overwritten when reported non-empty.
func (s *TargetService) RecordAgentInfo(id uuid.UUID, agentVersion, os, arch, goVersion string) error {
	tg, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	if agentVersion != "" {
		tg.AgentVersion = agentVersion
	}
	if os != "" {
		tg.AgentOS = os
	}
	if arch != "" {
		tg.AgentArch = arch
	}
	if goVersion != "" {
		tg.AgentGoVersion = goVersion
	}
	now := time.Now()
	tg.LastHeartbeatAt = &now
	return s.repo.Update(tg)
}
