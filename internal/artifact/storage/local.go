package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// storeIDFile names the identity marker written into the store root on first
// start. If the PVC ever silently remounts empty (wrong volume, unmounted
// claim), the marker disappears and startup refuses to proceed instead of
// letting artifacts be written into a container-local directory that dies
// with the pod. The identity check is file-local by design: cross-restart
// consistency against platform settings is layered on by the wiring (§7 of
// object-storage-switch.md), not by the driver.
const storeIDFile = ".store-id"

// tmpDirName is the staging directory for in-flight uploads. It MUST live on
// the same filesystem as the data files so rename stays atomic.
const tmpDirName = ".tmp"

// Local is the filesystem backend — the default artifact store. In
// production it is a PVC mount (RWO for a single hub replica, RWX — NFS /
// CephFS — for several); in dev it is a plain directory.
//
// Byte-plane API (Store): Put stages into .tmp and renames into place, so a
// downloader never sees a partial object; the sha256 is computed while
// streaming, never by re-reading.
//
// Legacy signed-URL API (Client): the HMAC-signed routes point back at the
// hub and are kept only for the runner's G-6 consume endpoint until the
// runner migrates to the streaming upload/download API.
type Local struct {
	root       string   // absolute dir all keys live under
	rootFS     *os.Root // traversal-hardened handle into root
	id         string   // content of .store-id
	secret     []byte   // HMAC signing secret
	publicBase string   // allow-hardcode: example base of the minted URLs (e.g. http://localhost:8080)
	// putLimit caps the body of the legacy HMAC PUT route; <= 0 (the
	// zero value) means unbounded. Wired via SetPutLimit so the route
	// cannot bypass the UploadStream size cap.
	putLimit int64
}

// SetPutLimit caps the legacy signed PUT route's request body (bytes).
// The main upload path applies its cap in the handler and again in Store.Put;
// this route predates both, so its cap lives here.
func (l *Local) SetPutLimit(maxBytes int64) { l.putLimit = maxBytes }

// NewLocal creates the root and .tmp directories if missing, establishes the
// .store-id marker (first start writes it, later starts verify it), and
// probes writability. Any failure is fatal at the call site: a store that
// cannot be written today is a store that loses artifacts tomorrow.
func NewLocal(root, signSecret, publicBase string) (*Local, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create artifact root %s: %w", abs, err)
	}
	if err := os.MkdirAll(filepath.Join(abs, tmpDirName), 0o755); err != nil {
		return nil, fmt.Errorf("storage: create tmp dir: %w", err)
	}
	rfs, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("storage: open root handle: %w", err)
	}
	id, err := ensureStoreID(rfs)
	if err != nil {
		return nil, err
	}
	if err := probeWritable(rfs); err != nil {
		return nil, fmt.Errorf("storage: artifact root %s is not writable: %w", abs, err)
	}
	return &Local{root: abs, rootFS: rfs, id: id, secret: []byte(signSecret), publicBase: strings.TrimRight(publicBase, "/")}, nil
}

// ensureStoreID reads the store identity marker, creating it on first start.
//
// 创建是原子的（O_EXCL）：多副本共享 RWX 卷时同时首启，两个副本都可能看到
// "文件不存在"，普通 WriteFile（O_CREATE|O_TRUNC）会让后写者覆盖先写者的
// UUID——败者内存里留着与盘上不一致的身份。O_EXCL 让恰好一个副本创建成功，
// 其余副本重读胜出者的 id 收敛到同一值（object-storage-switch.md §7 多副本
// 首启竞态）。
//
// 败者的重读可能撞上"文件已在、内容未落"的窗口（胜者刚 create 还没写完）：
// 先短等写者落盘再判定，不能把空文件直接当残骸改写——否则又回到互相覆盖。
// 只有空状态持续超过 waitStoreIDContent 的时限（真正的崩溃残骸）才截断重写；
// 残骸路径若仍有并发改写，盘上最后一份内容为准，错配方由 wiring 层的 DB
// 比对拦下（fail-closed）。首次初始化的 DB 登记由 wiring 层用集群租约串行化
// （cmd/hub/wire.go ensureFsStoreIdentity），本函数只保证盘上身份收敛。
func ensureStoreID(rfs *os.Root) (string, error) {
	for attempt := 0; attempt < 3; attempt++ {
		data, err := rfs.ReadFile(storeIDFile)
		if err == nil {
			if id := strings.TrimSpace(string(data)); id != "" {
				return id, nil
			}
			// 空文件 = 胜者正在写，或上次写入中断的残骸。先等写者。
			if id := waitStoreIDContent(rfs); id != "" {
				return id, nil
			}
			// 时限内仍是空：O_EXCL 在残骸上永远失败，截断重写。
			id := uuid.NewString()
			if err := rewriteStoreID(rfs, id); err != nil {
				return "", err
			}
			return id, nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("storage: read %s: %w", storeIDFile, err)
		}
		// 文件不存在：O_EXCL 竞争创建，恰好一个副本胜出。
		id := uuid.NewString()
		f, cerr := rfs.OpenFile(storeIDFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if os.IsExist(cerr) {
			continue // 对手副本先到：回环重读它的 id
		}
		if cerr != nil {
			return "", fmt.Errorf("storage: create %s: %w", storeIDFile, cerr)
		}
		if err := writeStoreIDContent(f, id); err != nil {
			return "", err
		}
		return id, nil
	}
	return "", fmt.Errorf("storage: %s creation race did not converge after retries", storeIDFile)
}

// waitStoreIDContent waits for a concurrently-created marker to receive its
// content (the winner's O_EXCL create and content write are back-to-back,
// microseconds apart; the wait only pays off against scheduler stalls).
var storeIDContentWait = 5 * time.Second

func waitStoreIDContent(rfs *os.Root) string {
	deadline := time.Now().Add(storeIDContentWait)
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		data, err := rfs.ReadFile(storeIDFile)
		if err == nil {
			if id := strings.TrimSpace(string(data)); id != "" {
				return id
			}
		} else if !os.IsNotExist(err) {
			return "" // 读错误交由调用方整体失败，这里只认"仍为空"
		}
	}
	return ""
}

// writeStoreIDContent writes and syncs one marker file (NFS: fsync before
// close — object-storage-switch.md §6, a crash must not leave a hole marker).
func writeStoreIDContent(f *os.File, id string) error {
	if _, err := f.WriteString(id + "\n"); err != nil {
		f.Close()
		return fmt.Errorf("storage: write %s: %w", storeIDFile, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("storage: fsync %s: %w", storeIDFile, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("storage: close %s: %w", storeIDFile, err)
	}
	return nil
}

// rewriteStoreID replaces the (empty) marker file with id. Only reached after
// waitStoreIDContent timed out, i.e. no active writer existed for seconds.
func rewriteStoreID(rfs *os.Root, id string) error {
	f, err := rfs.OpenFile(storeIDFile, os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("storage: rewrite %s: %w", storeIDFile, err)
	}
	return writeStoreIDContent(f, id)
}

// probeWritable writes and removes a scratch file through the root handle.
func probeWritable(rfs *os.Root) error {
	scritch := ".check-" + uuid.NewString()
	fh, err := rfs.Create(scritch)
	if err != nil {
		return err
	}
	if _, err := fh.WriteString("ok"); err != nil {
		fh.Close()
		_ = rfs.Remove(scritch)
		return err
	}
	if err := fh.Close(); err != nil {
		_ = rfs.Remove(scritch)
		return err
	}
	return rfs.Remove(scritch)
}

const storageRoute = "/api/v1/storage/"

// RoutePrefixPattern is the gin wildcard pattern the local driver's handler
// must be mounted under; it must match storageRoute.
func RoutePrefixPattern() string { return storageRoute + "*key" }

func (l *Local) sign(method, key string, exp int64) string {
	payload := fmt.Sprintf("%d|%s|%s", exp, method, key)
	mac := hmac.New(sha256.New, l.secret)
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (l *Local) presign(method, key string, expiry time.Duration) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	exp := time.Now().Add(expiry).Unix()
	sig := l.sign(method, key, exp)
	return fmt.Sprintf("%s%s%s?method=%s&exp=%d&sig=%s",
		l.publicBase, storageRoute, url.PathEscape(key), method, exp, sig), nil
}

func (l *Local) PresignDownload(key string, expiry time.Duration) (string, error) {
	return l.presign(http.MethodGet, key, expiry)
}

func (l *Local) PresignUpload(key string, expiry time.Duration) (string, error) {
	return l.presign(http.MethodPut, key, expiry)
}

// Delete removes the object; a missing object is a no-op success so GC
// retries are safe.
func (l *Local) Delete(_ context.Context, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	err := l.rootFS.Remove(key)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Put streams r into key atomically: the body is staged under .tmp (same
// filesystem as the data — the precondition for rename atomicity), sha256 is
// computed while streaming, the file is fsynced, then renamed into place. A
// download can therefore never observe a half-written artifact. maxSize <= 0
// means unbounded.
func (l *Local) Put(_ context.Context, key string, r io.Reader, maxSize int64) (ObjectInfo, error) {
	if err := ValidateKey(key); err != nil {
		return ObjectInfo{}, err
	}
	dir := key[:strings.LastIndex(key, "/")+1] // may be "" for root-level keys
	if dir != "" {
		if err := l.rootFS.MkdirAll(dir, 0o755); err != nil {
			return ObjectInfo{}, fmt.Errorf("storage: mkdir %s: %w", dir, err)
		}
	}
	tmpRel := tmpDirName + "/upload-" + uuid.NewString()
	tmp, err := l.rootFS.Create(tmpRel)
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("storage: stage tmp file: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			tmp.Close()
			_ = l.rootFS.Remove(tmpRel)
		}
	}()

	// maxSize <= 0 means unbounded — no LimitReader at all (a zero LimitReader
	// would swallow the whole body).
	src := io.Reader(r)
	if maxSize > 0 {
		src = io.LimitReader(r, maxSize+1) // one extra byte detects the overflow
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), src)
	if err != nil {
		if errors.Is(err, syscall.ENOSPC) {
			return ObjectInfo{}, fmt.Errorf("storage: artifact volume is full (ENOSPC): %w", err)
		}
		return ObjectInfo{}, fmt.Errorf("storage: write body: %w", err)
	}
	if maxSize > 0 && n > maxSize {
		return ObjectInfo{}, ErrTooLarge
	}
	if err := tmp.Sync(); err != nil {
		return ObjectInfo{}, fmt.Errorf("storage: fsync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return ObjectInfo{}, fmt.Errorf("storage: close: %w", err)
	}
	// os.Root.Rename refuses names that escape the root or cross symlinks —
	// the second hard line of defense after ValidateKey.
	if err := l.rootFS.Rename(tmpRel, key); err != nil {
		return ObjectInfo{}, fmt.Errorf("storage: publish %s: %w", key, err)
	}
	committed = true
	return ObjectInfo{Key: key, Size: n, SHA256: hex.EncodeToString(hash.Sum(nil)), ModTime: time.Now()}, nil
}

// Open returns a seekable reader over the stored bytes. SHA256 is left empty
// (re-reading the whole file to hash it would defeat streaming); the
// authoritative checksum lives in the artifacts table.
func (l *Local) Open(_ context.Context, key string) (io.ReadSeekCloser, ObjectInfo, error) {
	if err := ValidateKey(key); err != nil {
		return nil, ObjectInfo{}, err
	}
	f, err := l.rootFS.Open(key)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ObjectInfo{}, ErrNotFound
		}
		return nil, ObjectInfo{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, ObjectInfo{}, err
	}
	if st.IsDir() {
		f.Close()
		return nil, ObjectInfo{}, ErrNotFound
	}
	return f, ObjectInfo{Key: key, Size: st.Size(), ModTime: st.ModTime()}, nil
}

// Check probes that the artifact root is still writable (a PVC that lost its
// mount leaves a writable but wrong directory behind only in exotic cases;
// the .store-id check at construction catches the empty-volume case).
func (l *Local) Check(_ context.Context) error {
	return probeWritable(l.rootFS)
}

// PresignGet is a capability the filesystem backend genuinely lacks: downloads
// are streamed by the hub (ServeContent), and pretending to presign would
// silently change the security boundary. Callers downgrade on ErrUnsupported.
func (l *Local) PresignGet(_ context.Context, _, _ string, _ time.Duration) (string, error) {
	return "", ErrUnsupported
}

// StoreID exposes the .store-id content for startup logging / cross-checks.
func (l *Local) StoreID() string { return l.id }

// Compile-time assertions: the filesystem backend serves both the byte-plane
// Store and the legacy presign Client surface.
var (
	_ Store  = (*Local)(nil)
	_ Client = (*Local)(nil)
)

// CleanTmp removes staging files under .tmp older than maxAge and returns how
// many were removed. Used by the GC pass (crashed uploads leave residues);
// errors on individual files are skipped so one stuck file cannot block the
// sweep.
func (l *Local) CleanTmp(maxAge time.Duration) (int, error) {
	entries, err := os.ReadDir(filepath.Join(l.root, tmpDirName))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := l.rootFS.Remove(tmpDirName + "/" + e.Name()); err == nil {
				removed++
			}
		}
	}
	return removed, nil
}

// ListObjects walks the local root (optionally under a prefix) up to limit,
// returning keys in lexicographic order. Same contract as the S3 driver's.
//
// 半成品文件（上传中的 `.part`）刻意不出现在结果里：它们不是制品，把它们报成
// "孤儿对象"只会制造噪声，掩盖真实的残留。
func (l *Local) ListObjects(prefix string, limit int) ([]ObjectInfo, bool, error) {
	if prefix != "" {
		if err := ValidateKey(strings.TrimSuffix(prefix, "/")); err != nil {
			return nil, false, err
		}
	}
	root := l.root
	if prefix != "" {
		joined, err := l.resolve(strings.TrimSuffix(prefix, "/"))
		if err != nil {
			return nil, false, err
		}
		root = joined
	}

	out := make([]ObjectInfo, 0)
	truncated := false
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// root 不存在 = 尚无任何制品，不是错误（与"空桶"同义）。
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		rel, rerr := filepath.Rel(l.root, path)
		if rerr != nil {
			return rerr
		}
		// 内部保留路径（.tmp 暂存目录、.store-id 身份标记）不是制品，跳过
		// 整个子树，避免对账把内部状态当孤儿对象报告。rel "." 是 walk 根
		// 本身，不能按这条规则跳过。
		relSlash := filepath.ToSlash(rel)
		if relSlash != "." && strings.HasPrefix(relSlash, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".part") {
			return nil
		}
		if limit > 0 && len(out) == limit {
			truncated = true
			return filepath.SkipAll
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		out = append(out, ObjectInfo{Key: filepath.ToSlash(rel), Size: info.Size()})
		return nil
	})
	if walkErr != nil {
		return nil, false, walkErr
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, truncated, nil
}

// Enumerator is implemented by this driver; the reconciliation job asserts for
// it at wiring time.
var _ Enumerator = (*Local)(nil)

// resolve maps a request key to a path inside root, rejecting traversal.
func (l *Local) resolve(key string) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	p := filepath.Clean(filepath.Join(l.root, filepath.FromSlash(key)))
	if !strings.HasPrefix(p, l.root+string(filepath.Separator)) {
		return "", ErrBadKey
	}
	return p, nil
}

// verify checks method/expiry/signature for a signed storage request.
func (l *Local) verify(c *gin.Context, key string) bool {
	exp, err := strconv.ParseInt(c.Query("exp"), 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	sig := c.Query("sig")
	if sig == "" {
		return false
	}
	want := l.sign(c.Request.Method, key, exp)
	return hmac.Equal([]byte(want), []byte(sig))
}

// GinHandler serves the signed storage route (GET download / PUT upload).
// It is mounted OUTSIDE the auth middleware — the HMAC token is the
// authorization, so browser downloads (no Authorization header) work.
func (l *Local) GinHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		// gin's *key wildcard includes the leading "/", but signatures are
		// computed over the bare key — strip it back off.
		key := strings.TrimPrefix(c.Param("key"), "/")
		if raw, err := url.PathUnescape(key); err == nil {
			key = raw
		}
		if err := ValidateKey(key); err != nil {
			c.String(http.StatusBadRequest, "invalid key")
			return
		}
		if !l.verify(c, key) {
			c.String(http.StatusForbidden, "invalid or expired signature")
			return
		}
		path, err := l.resolve(key)
		if err != nil {
			c.String(http.StatusBadRequest, "invalid key")
			return
		}

		switch c.Request.Method {
		case http.MethodGet:
			f, err := os.Open(path)
			if err != nil {
				c.String(http.StatusNotFound, "object not found")
				return
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				c.String(http.StatusInternalServerError, "stat failed")
				return
			}
			c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(path)))
			http.ServeContent(c.Writer, c.Request, filepath.Base(path), st.ModTime(), f)
		case http.MethodPut:
			if l.putLimit > 0 {
				c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, l.putLimit)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				c.String(http.StatusInternalServerError, "mkdir failed")
				return
			}
			// 暂存文件放 .tmp 下唯一命名（与 Store.Put 同一目录），失败残留由
			// CleanTmp 按 .tmp 生命周期统一回收；此前落在数据目录的确定性
			// "<key>.part" 既没有清扫路径，又会被并发同键上传互相覆写。
			tmp := filepath.Join(l.root, tmpDirName, "legacy-"+uuid.NewString())
			if err := saveRequest(c, tmp); err != nil {
				_ = os.Remove(tmp)
				c.String(http.StatusInternalServerError, "write failed")
				return
			}
			if err := os.Rename(tmp, path); err != nil {
				_ = os.Remove(tmp)
				c.String(http.StatusInternalServerError, "rename failed")
				return
			}
			c.Status(http.StatusOK)
		default:
			c.String(http.StatusMethodNotAllowed, "method not allowed")
		}
	}
}

func saveRequest(c *gin.Context, path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.ReadFrom(c.Request.Body)
	return err
}
