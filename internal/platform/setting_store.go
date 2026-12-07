package platform

import (
	"errors"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	models "github.com/rouroumaibing/software-distribution-platform-hub/internal/platform/models"
)

// SettingStore reads/writes platform_settings rows. Tests inject fakes.
type SettingStore interface {
	Get(key string) (string, error) // gorm.ErrRecordNotFound = 未设置
	Put(key, value string) error
}

// GormSettingStore is the Postgres-backed SettingStore.
type GormSettingStore struct{ db *gorm.DB }

func NewGormSettingStore(db *gorm.DB) *GormSettingStore { return &GormSettingStore{db: db} }

func (s *GormSettingStore) Get(key string) (string, error) {
	var row models.Setting
	if err := s.db.Where("key = ?", key).First(&row).Error; err != nil {
		return "", err
	}
	return row.Value, nil
}

func (s *GormSettingStore) Put(key, value string) error {
	row := models.Setting{Key: key, Value: value}
	return s.db.Save(&row).Error
}

// LoadChangeWindow reads the change-window setting. 未设置/损坏 JSON → Enabled=false
// 的默认档（fail-open：管控未显式开启就放行——这是特性开关语义，与生产强审批
// 的 fail-closed 相反：变更窗口挡的是"方便"，不是"不可逆事故"）。
func LoadChangeWindow(store SettingStore) (ChangeWindow, error) {
	raw, err := store.Get(models.SettingKeyChangeWindow)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ChangeWindow{}, nil
	}
	if err != nil {
		return ChangeWindow{}, err
	}
	return ParseChangeWindow(raw), nil
}

// SaveChangeWindow validates then stores the change-window setting.
func SaveChangeWindow(store SettingStore, cw ChangeWindow) error {
	v, err := EncodeChangeWindow(cw)
	if err != nil {
		return err
	}
	return store.Put(models.SettingKeyChangeWindow, v)
}

// LoadArtifactFsIdentity reads the filesystem store identity record.
// found=false means the identity has not been registered yet (first start).
// A DB read failure is surfaced as-is: the wiring layer treats it as fatal —
// an unverifiable store identity must not boot (fail-closed, §7).
func LoadArtifactFsIdentity(db *gorm.DB) (id string, found bool, err error) {
	var row models.Setting
	if err := db.Where("key = ?", models.SettingKeyArtifactFsIdentity).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	if row.Value == "" {
		return "", false, nil
	}
	return row.Value, true, nil
}

// SaveArtifactFsIdentity registers the filesystem store identity, restricted
// to its dedicated key: the caller cannot write arbitrary keys or values
// through this path, and the write is compare-and-set — an insert that no-ops
// when the row already exists, followed by a read-back. Same value ⇒ success
// (idempotent re-runs and concurrent replicas agree, all of them derived
// their id from the one .store-id file); a different existing value ⇒ error,
// which the wiring layer turns into a fatal startup refusal.
func SaveArtifactFsIdentity(db *gorm.DB, id string) error {
	if id == "" {
		return errors.New("platform: empty artifact fs identity")
	}
	row := models.Setting{Key: models.SettingKeyArtifactFsIdentity, Value: id}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return fmt.Errorf("platform: save artifact fs identity: %w", err)
	}
	stored, found, err := LoadArtifactFsIdentity(db)
	if err != nil {
		return fmt.Errorf("platform: verify artifact fs identity: %w", err)
	}
	if !found || stored != id {
		return fmt.Errorf("platform: artifact fs identity conflict: stored %q, refusing to register %q", stored, id)
	}
	return nil
}
