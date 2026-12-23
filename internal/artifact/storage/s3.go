package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3 talks to any S3-compatible object store (MinIO / AWS S3 / OSS S3
// gateway) via minio-go. Presigned URLs let the console download and archive
// tasks upload directly against the store — the hub only mints the URLs.
type S3 struct {
	cli    *minio.Client
	bucket string
	region string
}

// S3Config carries the connection settings from hub configuration.
type S3Config struct {
	Endpoint         string // host:port, e.g. minio.infra.svc:9000
	AccessKey        string
	SecretKey        string
	Bucket           string
	Region           string
	Secure           bool // true for https
	SessionToken     string
	LookupIPTypeIPv4 bool // MinIO behind DNS-only k8s services needs this
}

// NewS3 validates the config and establishes a client (no network I/O —
// credential/endpoint sanity is checked lazily by the first request).
func NewS3(cfg S3Config) (*S3, error) {
	opts := &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, cfg.SessionToken),
		Secure: cfg.Secure,
		Region: cfg.Region,
	}
	cli, err := minio.New(cfg.Endpoint, opts)
	if err != nil {
		return nil, err
	}
	return &S3{cli: cli, bucket: cfg.Bucket, region: cfg.Region}, nil
}

// EnsureBucket creates the configured bucket when it does not exist. MinIO
// profiles enable this on activation so a fresh installation needs no separate
// bucket-bootstrap job; cloud profiles can leave it disabled because bucket
// provisioning there belongs to the account owner, not the application.
func (s *S3) EnsureBucket(ctx context.Context) error {
	exists, err := s.cli.BucketExists(ctx, s.bucket)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	return s.cli.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{Region: s.region})
}

// Check performs a read-only connectivity and credential probe against the
// configured bucket. Platform-admin save/test endpoints use it to reject an
// unusable profile before it is persisted or swapped in.
func (s *S3) Check(ctx context.Context) error {
	_, err := s.cli.BucketExists(ctx, s.bucket)
	return err
}

func (s *S3) PresignDownload(key string, expiry time.Duration) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	u, err := s.cli.PresignedGetObject(context.Background(), s.bucket, key, expiry, url.Values{})
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (s *S3) PresignUpload(key string, expiry time.Duration) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	u, err := s.cli.PresignedPutObject(context.Background(), s.bucket, key, expiry)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (s *S3) Delete(_ context.Context, key string) error {
	return s.cli.RemoveObject(context.Background(), s.bucket, key, minio.RemoveObjectOptions{})
}

// Put streams r into the bucket via minio-go's multipart path (size -1,
// streamed). A pump goroutine feeds the pipe while hashing; when the body
// exceeds maxSize the pump fails the pipe before the extra byte reaches the
// wire, and minio-go aborts the multipart upload, so no partial object ever
// becomes visible.
func (s *S3) Put(ctx context.Context, key string, r io.Reader, maxSize int64) (ObjectInfo, error) {
	if err := ValidateKey(key); err != nil {
		return ObjectInfo{}, err
	}
	// maxSize <= 0 means unbounded — no LimitReader at all (a zero LimitReader
	// would swallow the whole body), matching the filesystem driver.
	src := io.Reader(r)
	if maxSize > 0 {
		src = io.LimitReader(r, maxSize+1) // one extra byte detects the overflow
	}
	pr, pw := io.Pipe()
	// The read end must be closed BEFORE waiting on the pump: io.Pipe is
	// synchronous, so when PutObject returns early (transport error, ctx
	// cancel, client-side validation) the pump is stuck in pw.Write and
	// only closing the reader releases it. The deferred Close is a panic
	// safety net, not the primary release path (#93).
	defer pr.Close()
	hash := sha256.New()
	pumpErr := make(chan error, 1)
	go func() {
		n, err := io.Copy(io.MultiWriter(pw, hash), src)
		if err == nil && maxSize > 0 && n > maxSize {
			err = ErrTooLarge
		}
		pw.CloseWithError(err) // nil closes with EOF
		pumpErr <- err
	}()
	info, perr := s.cli.PutObject(ctx, s.bucket, key, pr, -1, minio.PutObjectOptions{})
	// Release the pump whatever PutObject did. On success the pump has
	// already closed pw and this is a no-op; on early return it unblocks the
	// pump with ErrClosedPipe so the receive below cannot hang.
	_ = pr.Close()
	rerr := <-pumpErr
	// Error precedence: a pump error other than ErrClosedPipe is a root cause
	// (ErrTooLarge, source read failure) that PutObject merely observed as a
	// failed body, so it wins. Otherwise PutObject's own error is real and
	// the pump's ErrClosedPipe is just our Close unblocking it.
	if rerr != nil && !errors.Is(rerr, io.ErrClosedPipe) {
		return ObjectInfo{}, rerr
	}
	if perr != nil {
		return ObjectInfo{}, fmt.Errorf("storage: put object: %w", perr)
	}
	if rerr != nil {
		return ObjectInfo{}, rerr
	}
	return ObjectInfo{Key: key, Size: info.Size, SHA256: hex.EncodeToString(hash.Sum(nil)), ModTime: info.LastModified}, nil
}

// Open returns a seekable reader over the object. minio-go's Object buffers
// enough to support Seek; Stat (a HEAD) fills the metadata.
func (s *S3) Open(ctx context.Context, key string) (io.ReadSeekCloser, ObjectInfo, error) {
	if err := ValidateKey(key); err != nil {
		return nil, ObjectInfo{}, err
	}
	obj, err := s.cli.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	st, err := obj.Stat()
	if err != nil {
		resp := minio.ToErrorResponse(err)
		if resp.Code == "NoSuchKey" {
			obj.Close()
			return nil, ObjectInfo{}, ErrNotFound
		}
		obj.Close()
		return nil, ObjectInfo{}, err
	}
	return obj, ObjectInfo{Key: key, Size: st.Size, ModTime: st.LastModified}, nil
}

// PresignGet mints a short-lived GET URL whose response carries the artifact
// filename in Content-Disposition — the unified download handler answers 302
// with it for object-store backends.
func (s *S3) PresignGet(ctx context.Context, key, filename string, ttl time.Duration) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	params := url.Values{}
	if filename != "" {
		params.Set("response-content-disposition",
			mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
		params.Set("response-content-type", "application/octet-stream")
	}
	u, err := s.cli.PresignedGetObject(ctx, s.bucket, key, ttl, params)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// ListObjects walks the bucket (optionally under a prefix) up to limit, in
// lexicographic key order. Used only by the B-16 orphan reconciliation job —
// it is a read-only, potentially expensive operation, which is why it lives on
// Enumerator rather than on Client.
//
// limit <= 0 means "no bound" (the caller decides; the reconciliation job
// always passes one so a multi-million-object bucket cannot exhaust memory).
func (s *S3) ListObjects(prefix string, limit int) ([]ObjectInfo, bool, error) {
	ctx := context.Background()
	// ListObjects 本身不校验 key（它不是对象 key 而是**前缀**），但仍拒绝绝对
	// 路径 / ".." 这类会让人误以为能越出桶的写法。
	if prefix != "" {
		if err := ValidateKey(strings.TrimSuffix(prefix, "/")); err != nil {
			return nil, false, err
		}
	}
	ch := s.cli.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true})
	out := make([]ObjectInfo, 0)
	for obj := range ch {
		if obj.Err != nil {
			return nil, false, obj.Err
		}
		if obj.Key == "" || strings.HasSuffix(obj.Key, "/") {
			continue // 目录占位对象不是制品
		}
		if limit > 0 && len(out) == limit {
			return out, true, nil
		}
		out = append(out, ObjectInfo{Key: obj.Key, Size: obj.Size, ModTime: obj.LastModified})
	}
	return out, false, nil
}

// Enumerator is implemented by this driver; the reconciliation job asserts for
// it at wiring time.
var (
	_ Enumerator = (*S3)(nil)
	_ Store      = (*S3)(nil)
	_ Client     = (*S3)(nil)
)
