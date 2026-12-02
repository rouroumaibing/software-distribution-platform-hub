package storage

import (
	"context"
	"errors"
	"io"
	"time"
)

// Store is the driver-agnostic byte plane behind the artifact library. The
// business layer (upload handler / download handler / GC) depends only on
// this interface, so switching drivers never touches上层 code.
//
// Two drivers implement it today:
//
//   - Local: the filesystem backend (PVC/RWX in production) — the default.
//     Downloads are streamed by the hub; PresignGet reports ErrUnsupported.
//   - S3: any customer-provided S3-compatible store (MinIO / OBS / OSS /
//     COS / AWS S3). Downloads answer with a short-lived presigned URL.
//
// The older Client interface (presign-only upload/download URLs) remains for
// the G-6 runner consume endpoint until the runner migrates to the streaming
// API; drivers implement both during the transition.
type Store interface {
	// Put streams r into key, rejecting bodies larger than maxSize (a
	// non-positive maxSize means unbounded). The write must be atomic from
	// the reader's point of view: downloaders never observe a partial body.
	Put(ctx context.Context, key string, r io.Reader, maxSize int64) (ObjectInfo, error)
	// Open returns a seekable reader plus metadata. ErrNotFound when the
	// key does not exist.
	Open(ctx context.Context, key string) (io.ReadSeekCloser, ObjectInfo, error)
	// Delete removes the object; a missing object is a no-op success so GC
	// retries are safe.
	Delete(ctx context.Context, key string) error
	// PresignGet mints a short-lived download URL that carries the given
	// filename in the response Content-Disposition. Filesystem-backed
	// drivers must return ErrUnsupported — the hub streams those downloads
	// itself and must not pretend to support presigning.
	PresignGet(ctx context.Context, key, filename string, ttl time.Duration) (string, error)
	// Check performs a startup/self-service liveness probe (directory
	// writable / bucket reachable). It must not create durable state.
	Check(ctx context.Context) error
}

// Sentinel errors shared by all drivers:
//   - ErrUnsupported: a capability this driver genuinely lacks (e.g.
//     PresignGet on the filesystem backend).
//   - ErrNotFound: Open/Delete on a key that does not exist.
//   - ErrTooLarge: an upload body that exceeded maxSize.
var (
	ErrUnsupported = errors.New("storage: operation not supported by this driver")
	ErrNotFound    = errors.New("storage: object not found")
	ErrTooLarge    = errors.New("storage: upload exceeds the configured size limit")
)
