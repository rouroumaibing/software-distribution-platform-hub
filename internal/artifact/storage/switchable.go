package storage

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// ErrListingUnsupported reports that the currently active driver cannot list
// objects. It is distinct from ErrNotConfigured so reconciliation can tell
// "no store at all" apart from "store works but cannot enumerate".
var ErrListingUnsupported = errors.New("storage: current driver does not support listing")

// Switchable is a stable store whose backing driver can be replaced at
// runtime. Services and background jobs hold this pointer for the process
// lifetime; an admin switching the object store only swaps the inner driver.
// It satisfies both Store and Client so the legacy presign endpoints and the
// byte-plane handlers follow the same live driver.
type Switchable struct {
	mu     sync.RWMutex
	client Client
}

func NewSwitchable(c Client) *Switchable { return &Switchable{client: c} }

// Swap replaces the active driver. A nil client is valid and means
// "unconfigured": every store call then returns ErrNotConfigured.
func (s *Switchable) Swap(c Client) {
	s.mu.Lock()
	s.client = c
	s.mu.Unlock()
}

func (s *Switchable) Current() Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.client
}

// SupportsListing reports whether the active driver can enumerate objects.
// Reconciliation uses it to skip honestly instead of reporting a false clean.
func (s *Switchable) SupportsListing() bool {
	_, ok := s.Current().(Enumerator)
	return ok
}

func (s *Switchable) PresignDownload(key string, expiry time.Duration) (string, error) {
	c := s.Current()
	if c == nil {
		return "", ErrNotConfigured
	}
	return c.PresignDownload(key, expiry)
}

func (s *Switchable) PresignUpload(key string, expiry time.Duration) (string, error) {
	c := s.Current()
	if c == nil {
		return "", ErrNotConfigured
	}
	return c.PresignUpload(key, expiry)
}

func (s *Switchable) Delete(ctx context.Context, key string) error {
	c := s.Current()
	if c == nil {
		return ErrNotConfigured
	}
	return c.Delete(ctx, key)
}

func (s *Switchable) ListObjects(prefix string, limit int) ([]ObjectInfo, bool, error) {
	c := s.Current()
	if c == nil {
		return nil, false, ErrNotConfigured
	}
	en, ok := c.(Enumerator)
	if !ok {
		return nil, false, ErrListingUnsupported
	}
	return en.ListObjects(prefix, limit)
}

// --- Store byte-plane: forwarded to the live driver ---

func (s *Switchable) Put(ctx context.Context, key string, r io.Reader, maxSize int64) (ObjectInfo, error) {
	st, err := s.currentStore()
	if err != nil {
		return ObjectInfo{}, err
	}
	return st.Put(ctx, key, r, maxSize)
}

func (s *Switchable) Open(ctx context.Context, key string) (io.ReadSeekCloser, ObjectInfo, error) {
	st, err := s.currentStore()
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	return st.Open(ctx, key)
}

func (s *Switchable) PresignGet(ctx context.Context, key, filename string, ttl time.Duration) (string, error) {
	st, err := s.currentStore()
	if err != nil {
		return "", err
	}
	return st.PresignGet(ctx, key, filename, ttl)
}

func (s *Switchable) Check(ctx context.Context) error {
	st, err := s.currentStore()
	if err != nil {
		return err
	}
	return st.Check(ctx)
}

func (s *Switchable) currentStore() (Store, error) {
	c := s.Current()
	if c == nil {
		return nil, ErrNotConfigured
	}
	st, ok := c.(Store)
	if !ok {
		return nil, ErrUnsupported
	}
	return st, nil
}

var (
	_ Client     = (*Switchable)(nil)
	_ Enumerator = (*Switchable)(nil)
	_ Store      = (*Switchable)(nil)
)
