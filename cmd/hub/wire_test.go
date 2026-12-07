package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	artifactstorage "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
)

// A typed-nil driver pointer must not escape as a non-nil ObjectDeleter.
// Retention GC checks the interface for nil before calling Delete, so a
// wrapped nil pointer would pass the check and panic on the first call.
func TestObjectDeleterFromDriversRejectsTypedNil(t *testing.T) {
	var local *artifactstorage.Local
	var s3 *artifactstorage.S3

	if got := objectDeleterFromDrivers(local, s3); got != nil {
		t.Fatalf("both drivers nil: want nil deleter, got %T", got)
	}
	if got := objectDeleterFromDrivers(nil, s3); got != nil {
		t.Fatalf("typed-nil s3: want nil deleter, got %T", got)
	}

	realLocal := &artifactstorage.Local{}
	realS3 := &artifactstorage.S3{}
	if got := objectDeleterFromDrivers(realLocal, s3); got == nil {
		t.Fatal("local driver present: want non-nil deleter")
	}
	if got := objectDeleterFromDrivers(local, realS3); got == nil {
		t.Fatal("s3 driver present with typed-nil local: want non-nil deleter")
	}
	if got := objectDeleterFromDrivers(realLocal, realS3); got != realLocal {
		t.Fatal("local driver takes precedence")
	}
}

// fakeFsIdentity records calls to the restricted accessors so tests can drive
// ensureFsStoreIdentity through its four states and the lease-wait loop.
type fakeFsIdentity struct {
	record      string // empty = no record yet
	found       bool
	loadErr     error
	saveErr     error
	loadHook    func() (string, bool, error) // optional load override
	savedIDs    []string
	savedOnCall int
}

func (f *fakeFsIdentity) access() fsIdentityAccess {
	load := func() (string, bool, error) { return f.record, f.found, f.loadErr }
	if f.loadHook != nil {
		load = f.loadHook
	}
	return fsIdentityAccess{
		load: load,
		save: func(id string) error {
			if f.saveErr != nil {
				return f.saveErr
			}
			f.savedIDs = append(f.savedIDs, id)
			f.found, f.record = true, id
			return nil
		},
	}
}

func TestEnsureFsStoreIdentityAgreesWithRecord(t *testing.T) {
	fake := &fakeFsIdentity{record: "vol-id", found: true}
	if err := ensureFsStoreIdentity(fake.access(), nil, "vol-id", time.Second); err != nil {
		t.Fatalf("matching identity must pass: %v", err)
	}
}

func TestEnsureFsStoreIdentityRejectsMismatch(t *testing.T) {
	fake := &fakeFsIdentity{record: "db-id", found: true}
	err := ensureFsStoreIdentity(fake.access(), nil, "vol-id", time.Second)
	if err == nil || !strings.Contains(err.Error(), "swapped volume") {
		t.Fatalf("want mismatch refusal, got %v", err)
	}
}

func TestEnsureFsStoreIdentityRejectsUnreadableRecord(t *testing.T) {
	fake := &fakeFsIdentity{loadErr: errors.New("db down")}
	err := ensureFsStoreIdentity(fake.access(), nil, "vol-id", time.Second)
	if err == nil {
		t.Fatal("unreadable record must refuse startup (fail-closed)")
	}
}

func TestEnsureFsStoreIdentitySingleInstanceRegistersImmediately(t *testing.T) {
	fake := &fakeFsIdentity{}
	if err := ensureFsStoreIdentity(fake.access(), nil, "vol-id", time.Second); err != nil {
		t.Fatalf("single instance first start: %v", err)
	}
	if len(fake.savedIDs) != 1 || fake.savedIDs[0] != "vol-id" {
		t.Fatalf("saved = %v, want [vol-id]", fake.savedIDs)
	}
}

// Standby waits for the lease: master flips true on the third poll, the
// record then appears through the save — the standby converges instead of
// registering a parallel copy.
func TestEnsureFsStoreIdentityStandbyWaitsForLease(t *testing.T) {
	fake := &fakeFsIdentity{}
	polls := 0
	isMaster := func() bool {
		polls++
		return polls >= 3
	}
	if err := ensureFsStoreIdentity(fake.access(), isMaster, "vol-id", 10*time.Second); err != nil {
		t.Fatalf("standby converging after lease: %v", err)
	}
	if polls < 3 {
		t.Fatalf("standby registered before holding the lease (polls=%d)", polls)
	}
	if len(fake.savedIDs) != 1 || fake.savedIDs[0] != "vol-id" {
		t.Fatalf("saved = %v, want [vol-id]", fake.savedIDs)
	}
}

// A standby that never holds the lease and never sees a record is refused
// after the wait budget — proceeding would serve artifacts off an unverified
// volume.
func TestEnsureFsStoreIdentityStandbyTimesOut(t *testing.T) {
	fake := &fakeFsIdentity{}
	err := ensureFsStoreIdentity(fake.access(), func() bool { return false }, "vol-id", 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "never held the coordination lease") {
		t.Fatalf("want lease-wait timeout refusal, got %v", err)
	}
	if len(fake.savedIDs) != 0 {
		t.Fatalf("timed-out standby must not register: %v", fake.savedIDs)
	}
}

// The master may write the record between the standby's polls: the standby
// must accept it without saving a second copy.
func TestEnsureFsStoreIdentityStandbyAcceptsLateRecord(t *testing.T) {
	fake := &fakeFsIdentity{}
	calls := 0
	fake.loadHook = func() (string, bool, error) {
		calls++
		if calls >= 3 {
			return "vol-id", true, nil
		}
		return "", false, nil
	}
	err := ensureFsStoreIdentity(fake.access(), func() bool { return false }, "vol-id", 10*time.Second)
	if err != nil {
		t.Fatalf("late record must converge: %v", err)
	}
	if len(fake.savedIDs) != 0 {
		t.Fatalf("standby must not save when the record appears: %v", fake.savedIDs)
	}
}
