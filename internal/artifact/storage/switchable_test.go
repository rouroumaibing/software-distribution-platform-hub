package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeClient struct {
	prefix string
}

func (f *fakeClient) PresignDownload(key string, _ time.Duration) (string, error) {
	return f.prefix + "/get/" + key, nil
}

func (f *fakeClient) PresignUpload(key string, _ time.Duration) (string, error) {
	return f.prefix + "/put/" + key, nil
}

func (f *fakeClient) Delete(_ context.Context, _ string) error { return nil }

type listingClient struct{ fakeClient }

func (l *listingClient) ListObjects(_ string, _ int) ([]ObjectInfo, bool, error) {
	return nil, false, nil
}

func TestSwitchableSwapsActiveDriver(t *testing.T) {
	s := NewSwitchable(&fakeClient{prefix: "first"})
	if got, _ := s.PresignDownload("a", time.Minute); got != "first/get/a" {
		t.Fatalf("initial driver: %q", got)
	}
	s.Swap(&fakeClient{prefix: "second"})
	if got, _ := s.PresignUpload("b", time.Minute); got != "second/put/b" {
		t.Fatalf("swapped driver: %q", got)
	}
}

func TestSwitchableNilAndListingSemantics(t *testing.T) {
	s := NewSwitchable(nil)
	if _, err := s.PresignDownload("a", time.Minute); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("nil client: %v", err)
	}
	if s.SupportsListing() {
		t.Fatal("nil client must not advertise listing")
	}
	s.Swap(&fakeClient{prefix: "plain"})
	if _, _, err := s.ListObjects("", 1); !errors.Is(err, ErrListingUnsupported) {
		t.Fatalf("driver without Enumerator: %v", err)
	}
	s.Swap(&listingClient{fakeClient{prefix: "listing"}})
	if !s.SupportsListing() {
		t.Fatal("listing client must advertise listing")
	}
	if _, _, err := s.ListObjects("", 1); err != nil {
		t.Fatalf("listing client: %v", err)
	}
}
