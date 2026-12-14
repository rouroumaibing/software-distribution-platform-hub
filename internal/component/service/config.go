package service

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
)

// EnvKeyResolver resolves an environment id to its human-readable key, so the
// config audit trail can carry a denormalized environment_key snapshot. The FK
// from component_config_history.environment_id to environments was dropped
// (B-14 / DELETE-CONTRACT §6.6-2) precisely so history outlives environment
// deletion; the snapshot is what keeps a deleted environment's rows readable.
//
// Deliberately a one-method interface returning a plain string: the component
// package must not import environment/models just to read a single column.
type EnvKeyResolver interface {
	ResolveKey(envID uuid.UUID) (string, error)
}

type ComponentConfigService struct {
	repo    *repository.ComponentConfigRepository
	envKeys EnvKeyResolver
	// snapshots versions the whole-environment config on every mutation
	// (ui-12 §4.1/§4.2). Optional — nil (legacy wiring / tests) means no
	// snapshot capture happens.
	snapshots *ConfigSnapshotService
}

// AttachSnapshots wires the versioning hook after construction (main.go) so
// existing constructors and tests keep compiling unchanged.
func (s *ComponentConfigService) AttachSnapshots(svc *ConfigSnapshotService) {
	s.snapshots = svc
}

func NewComponentConfigService(repo *repository.ComponentConfigRepository, envKeys EnvKeyResolver) *ComponentConfigService {
	return &ComponentConfigService{repo: repo, envKeys: envKeys}
}

func (s *ComponentConfigService) List(componentID uuid.UUID, environmentID *uuid.UUID, p common.Pagination) ([]models.ComponentConfig, int64, error) {
	return s.repo.FindByComponentID(componentID, environmentID, p)
}

// GetByKey resolves the config row for a (component, key) pair; pass a nil
// environmentID to match the global default row.
func (s *ComponentConfigService) GetByKey(componentID uuid.UUID, key string, environmentID *uuid.UUID) (*models.ComponentConfig, error) {
	return s.repo.GetByKey(componentID, key, environmentID)
}

// envKeySnapshot resolves the environment key stamped onto a history row. A nil
// environment (global default config) yields "". A resolution failure is logged
// and degrades to "" rather than blocking the config write — the audit row
// records what happened, it is not a correctness gate.
func (s *ComponentConfigService) envKeySnapshot(envID *uuid.UUID) string {
	if envID == nil || s.envKeys == nil {
		return ""
	}
	key, err := s.envKeys.ResolveKey(*envID)
	if err != nil {
		applog.Warnf("component config: cannot resolve environment key for %s: %v", envID, err)
		return ""
	}
	return key
}

// Upsert creates or updates a config key and writes an audit row. Secret
// values never get logged into history in plaintext — only the fact that
// a change happened.
//
// changedBy is the author's RBAC subject (the Keycloak `sub`, §5.3). It is nil
// only when the request carried no identity at all: per D3 there is no local
// SecretMaskValue 是 secret 配置在 API 响应（列表）与审计历史里的统一掩码。
// Upsert 把回传的同名值视为「不改」sentinel：客户端编辑 secret 行时拿到的是
// 掩码，原样保存即保留原值，不会把掩码字面量写回存储。
const SecretMaskValue = "<secret>"

// Upsert writes the config row (create-or-overwrite) and appends an audit
// trail row. changedBy is the caller's RBAC subject (`sub` claim): history
// rows denormalize it because config rows are component-scoped and the
// audit trail records the subject or nothing — never a local uuid that no
// one can resolve back to a person.
func (s *ComponentConfigService) Upsert(cfg *models.ComponentConfig, changedBy *string) error {
	action := "update"
	if cfg.ID == uuid.Nil {
		action = "create"
	}
	// Sentinel：secret 行的掩码回传 = 保留存储值（不落库掩码字面量）。
	// 行不存在时掩码无处回填，拒绝写入而非把 "<secret>" 当真实值落库。
	if cfg.IsSecret && cfg.Value == SecretMaskValue {
		old, err := s.repo.GetByKey(cfg.ComponentID, cfg.Key, cfg.EnvironmentID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("secret %q 尚不存在，无法以掩码值创建", cfg.Key)
			}
			return err
		}
		cfg.Value = old.Value
	}
	if err := s.repo.Update(cfg); err != nil {
		return err
	}
	newValue := cfg.Value
	if cfg.IsSecret {
		newValue = "<secret>"
	}
	if err := s.repo.LogHistory(&models.ComponentConfigHistory{
		ComponentID:    cfg.ComponentID,
		EnvironmentID:  cfg.EnvironmentID,
		EnvironmentKey: s.envKeySnapshot(cfg.EnvironmentID),
		Key:            cfg.Key,
		Action:         action,
		NewValue:       newValue,
		ChangedBy:      changedBy,
	}); err != nil {
		applog.Warnf("config history append failed (non-blocking): %v", err)
	}
	if s.snapshots != nil {
		// Whole-environment version capture (§4.1). Non-blocking: a snapshot
		// failure must not fail the config write the user already got.
		comment := "配置变更 " + cfg.Key
		if err := s.snapshots.Capture(cfg.ComponentID, cfg.EnvironmentID, comment, changedBy); err != nil {
			applog.Warnf("config snapshot capture failed (non-blocking): %v", err)
		}
	}
	return nil
}

// Delete removes a config key and writes a delete row to the audit trail,
// capturing the last value as OldValue (masked when secret). changedBy is the
// author's RBAC subject, same contract as Upsert.
func (s *ComponentConfigService) Delete(id uuid.UUID, changedBy *string) error {
	var old *models.ComponentConfig
	old, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	if err := s.repo.Delete(id); err != nil {
		return err
	}
	oldValue := old.Value
	if old.IsSecret {
		oldValue = "<secret>"
	}
	if err := s.repo.LogHistory(&models.ComponentConfigHistory{
		ComponentID:    old.ComponentID,
		EnvironmentID:  old.EnvironmentID,
		EnvironmentKey: s.envKeySnapshot(old.EnvironmentID),
		Key:            old.Key,
		Action:         "delete",
		OldValue:       oldValue,
		ChangedBy:      changedBy,
	}); err != nil {
		applog.Warnf("config history append failed (non-blocking): %v", err)
	}
	if s.snapshots != nil {
		comment := "删除配置 " + old.Key
		if err := s.snapshots.Capture(old.ComponentID, old.EnvironmentID, comment, changedBy); err != nil {
			applog.Warnf("config snapshot capture failed (non-blocking): %v", err)
		}
	}
	return nil
}
