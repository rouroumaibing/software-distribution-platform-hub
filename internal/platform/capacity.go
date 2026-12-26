package platform

import (
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"

	models "github.com/rouroumaibing/software-distribution-platform-hub/internal/platform/models"
)

// ExecCapacity is the platform-level execution-capacity setting (hub#106):
// how many exec Jobs the hub may keep in flight on the base cluster at once.
// It replaces the deploy-time EXEC_CONCURRENCY once an administrator has
// saved a value; until then the executor keeps using the env default so an
// upgrade never silently changes a cluster's tuned limit.
type ExecCapacity struct {
	MaxConcurrentJobs int `json:"maxConcurrentJobs"`
}

// Bounds for MaxConcurrentJobs. The floor of 1 keeps the gate from parking
// the executor forever; the ceiling guards against a typo admitting more
// Jobs than any realistic base cluster can schedule.
const (
	ExecCapacityMin = 1
	ExecCapacityMax = 500
)

// Validate reports whether the value is inside the admissible range.
func (c ExecCapacity) Validate() error {
	if c.MaxConcurrentJobs < ExecCapacityMin || c.MaxConcurrentJobs > ExecCapacityMax {
		return fmt.Errorf("maxConcurrentJobs 须在 %d–%d 之间，收到 %d", ExecCapacityMin, ExecCapacityMax, c.MaxConcurrentJobs)
	}
	return nil
}

// LoadExecCapacity reads the execution-capacity setting. found=false means
// no usable value is stored — the row is missing or its JSON is damaged —
// and the caller must fall back to its deploy-time default. A DB failure
// other than "not found" is surfaced as-is so a flaky database never gets
// mistaken for "unset".
func LoadExecCapacity(store SettingStore) (c ExecCapacity, found bool, err error) {
	raw, err := store.Get(models.SettingKeyExecCapacity)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ExecCapacity{}, false, nil
	}
	if err != nil {
		return ExecCapacity{}, false, err
	}
	var out ExecCapacity
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return ExecCapacity{}, false, nil
	}
	if out.Validate() != nil {
		// A value outside the range cannot have been written by this API;
		// treat it like a damaged row rather than enforcing a bad limit.
		return ExecCapacity{}, false, nil
	}
	return out, true, nil
}

// SaveExecCapacity validates then stores the execution-capacity setting.
func SaveExecCapacity(store SettingStore, c ExecCapacity) error {
	if err := c.Validate(); err != nil {
		return err
	}
	v, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("platform: encode exec capacity: %w", err)
	}
	return store.Put(models.SettingKeyExecCapacity, string(v))
}

// GormSettingStoreCapacity adapts a SettingStore to the executor's
// CapacitySource (the executor package must not import platform). When no
// value is stored it reports fallback so the executor keeps its env default.
type GormSettingStoreCapacity struct {
	store    SettingStore
	fallback int
}

// NewExecCapacitySource wraps a SettingStore with the deploy-time fallback.
func NewExecCapacitySource(store SettingStore, fallback int) *GormSettingStoreCapacity {
	return &GormSettingStoreCapacity{store: store, fallback: fallback}
}

// ExecCapacity returns the effective in-flight limit.
func (s *GormSettingStoreCapacity) ExecCapacity() (int, error) {
	c, found, err := LoadExecCapacity(s.store)
	if err != nil {
		return 0, err
	}
	if !found {
		return s.fallback, nil
	}
	return c.MaxConcurrentJobs, nil
}
