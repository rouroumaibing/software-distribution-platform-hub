package objectstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"

	artifactstorage "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
)

// Store is the platform_settings KV surface. The hub's GormSettingStore already
// satisfies it; the narrow interface keeps this package testable without PG.
type Store interface {
	Get(key string) (string, error)
	Put(key, value string) error
}

func marshalStored(s Stored) (string, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Unmarshal parses a stored profile. Corrupt JSON is an error rather than a
// silent reset: falling back to the bootstrap profile after an admin edit
// would be an invisible config change.
func Unmarshal(raw string) (Stored, error) {
	var s Stored
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return Stored{}, err
	}
	return s, nil
}

// Load returns (profile, found, error). A missing setting is not an error —
// the chart-provided bootstrap profile stays in effect until an admin saves.
func Load(store Store) (Stored, bool, error) {
	raw, err := store.Get(SettingKey)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Stored{}, false, nil
	}
	if err != nil {
		return Stored{}, false, err
	}
	s, err := Unmarshal(raw)
	if err != nil {
		return Stored{}, false, err
	}
	return s, true, nil
}

func Save(store Store, raw string) error { return store.Put(SettingKey, raw) }

// NewRevision mints an opaque marker for each saved profile. Replicas compare
// it on poll; a change means "rebuild the client and swap".
func NewRevision() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// EnsureBucket makes the target bucket usable for a fresh MinIO deployment.
// Cloud profiles should disable this: bucket creation there is an account-level
// operation and must not be attempted with runtime credentials.
func EnsureBucket(ctx context.Context, client artifactstorage.Client, enabled bool) error {
	if !enabled {
		return nil
	}
	s3, ok := client.(*artifactstorage.S3)
	if !ok {
		return errors.New("objectstore: autoCreateBucket requires the s3 driver")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return s3.EnsureBucket(ctx)
}
