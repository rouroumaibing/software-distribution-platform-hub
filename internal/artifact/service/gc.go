package service

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/models"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
)

// ArtifactGC is the **retention garbage collector** for artifacts: it enforces
// `expires_at` (backlog B-16 收口 —— 此前该列没有任何读取点，等于一句空话）。
//
// 它与 ArtifactReconciler 是**两件事**，别混：
//   - Reconciler 比对"DB 行集合 vs 对象集合"，输入**有合法歧义**（归档任务刚上传完、
//     DB 行还没落库的这一刻，"有对象没行"完全正常）⇒ 只报告、不删。
//   - GC 的输入**没有歧义**：`expires_at < now()` 是运维自己写下的保留期声明，一条
//     过期行就是一条"按声明该删"的行 ⇒ 它可以真的删。
//
// 这条区分是本批唯一的争议取舍（双向钢人见 plan §15.3）：不是因为"删对象危险"就一律
// 只报告 —— 危险的是**推断**，不是**执行**。运维显式声明过的意图，执行它才是对的。
//
// 仍然是**默认关闭、按批处理**：一次部署不该悄悄打开一个会删数据的作业，
// 而一批也不该无界（见 DefaultArtifactGCBatch）。
type ArtifactGC struct {
	repo  ExpiredArtifactSource
	store ObjectDeleter
	batch int
	// --- GC 四件事的第 2、3 件（object-storage-switch.md §11）---
	stale   StaleUploadSource // nil = pass disabled
	cleaner TmpCleaner        // nil = pass disabled
	// uploadStaleAfter bounds how long an uploading row may live; tmpMaxAge
	// bounds staging file survival after the last write.
	uploadStaleAfter time.Duration
	tmpMaxAge        time.Duration
}

// Defaults for the lifecycle sweeps (§11): an upload is considered crashed
// after 24h, staging residues after 1h.
const (
	DefaultUploadStaleAfter = 24 * time.Hour
	DefaultTmpMaxAge        = time.Hour
)

// ExpiredArtifactSource is the DB side: the expired rows plus the two mutations
// the pass needs. Narrow on purpose, so the pass is testable without Postgres
// (与 reconciler 的 StorageKeySource 同一手法)。
type ExpiredArtifactSource interface {
	// FindExpired returns expired rows, oldest first, **including** rows already
	// marked pending deletion (those are the retries).
	FindExpired(now time.Time, limit int) ([]models.Artifact, error)
	// MarkCleanupPending records an outstanding object removal.
	MarkCleanupPending(id uuid.UUID) error
	// Delete drops the metadata row (the artifact has no soft-delete).
	Delete(id uuid.UUID) error
}

// ObjectDeleter is the store side; only the delete capability (a strict
// subset of storage.Client — GC never presigns).
type ObjectDeleter interface {
	Delete(ctx context.Context, key string) error
}

// StaleUploadSource is the DB side of GC pass #2: rows stuck in the
// uploading phase past the stale threshold.
type StaleUploadSource interface {
	// FindStaleUploads returns uploading rows created before the cutoff,
	// oldest first.
	FindStaleUploads(cutoff time.Time, limit int) ([]models.Artifact, error)
}

// TmpCleaner is the store side of GC pass #3: the staging directory sweep.
// Both Store drivers can answer it; the Switchable forwards to the live
// driver, so a mid-flight admin switch only affects the next pass.
type TmpCleaner interface {
	// CleanTmp removes staging files older than maxAge, returning the count.
	CleanTmp(maxAge time.Duration) (int, error)
}

// DefaultArtifactGCBatch bounds how many rows one pass touches. The bound exists
// because each row costs one blocking store call: an unbounded backlog of expired
// artifacts must not turn a single pass into thousands of sequential round-trips
// (the next tick continues where this one stopped — the job is incremental).
const DefaultArtifactGCBatch = 100

// NewArtifactGC builds the collector. A nil store is valid (object storage
// unconfigured): metadata GC still runs, and no object calls are made.
//
// 调用方从具体驱动指针构造 ObjectDeleter（见 cmd/hub/wire.go 的
// objectDeleterFromDrivers），避免底层指针为 nil 的接口被视为"已配置"而在
// Delete 上 panic。
func NewArtifactGC(repo ExpiredArtifactSource, store ObjectDeleter, batch int) *ArtifactGC {
	if batch <= 0 {
		batch = DefaultArtifactGCBatch
	}
	return &ArtifactGC{
		repo:             repo,
		store:            store,
		batch:            batch,
		uploadStaleAfter: DefaultUploadStaleAfter,
		tmpMaxAge:        DefaultTmpMaxAge,
	}
}

// WithLifecycleSweeps wires GC passes 2 and 3. Passing nil either argument
// disables that pass.
func (g *ArtifactGC) WithLifecycleSweeps(stale StaleUploadSource, cleaner TmpCleaner, uploadStaleAfter, tmpMaxAge time.Duration) *ArtifactGC {
	g.stale = stale
	g.cleaner = cleaner
	if uploadStaleAfter > 0 {
		g.uploadStaleAfter = uploadStaleAfter
	}
	if tmpMaxAge > 0 {
		g.tmpMaxAge = tmpMaxAge
	}
	return g
}

// GCReport is the outcome of one pass.
type GCReport struct {
	CalledAt time.Time `json:"calledAt"`
	Batch    int       `json:"batch"`
	// Scanned is the number of expired rows this pass looked at.
	Scanned int `json:"scanned"`
	// Deleted is rows whose object was removed (or absent) and whose metadata
	// row was then dropped.
	Deleted int `json:"deleted"`
	// ObjectsFailed is rows retained because the object delete failed; they are
	// marked pending deletion and retried next pass.
	ObjectsFailed int `json:"objectsFailed"`
	// RowsFailed is rows whose object was gone but whose metadata delete failed.
	// Next pass retries them (the object delete is idempotent on a missing key).
	RowsFailed int `json:"rowsFailed"`
	// PendingSample names up to a handful of keys that failed, so the log line
	// is actionable without dumping an unbounded backlog.
	PendingSample []string `json:"pendingSample,omitempty"`
	// StaleUploads is the number of crashed uploading rows removed (pass 2).
	StaleUploads int `json:"staleUploads"`
	// TmpRemoved is the number of staging residues deleted (pass 3).
	TmpRemoved int `json:"tmpRemoved"`
}

// Failed reports whether the pass left anything for a human to look at.
func (r GCReport) Failed() bool { return r.ObjectsFailed > 0 || r.RowsFailed > 0 }

// MaxGCSample caps how many failing keys the report carries.
const MaxGCSample = 20

// RunOnce performs one bounded pass.
//
// 删除顺序 = **先对象、后行**，与 ArtifactService.Delete 相反，且是刻意的：
//   - Delete() 面对的是"用户点删除"的即时语义，元数据是权威记录，先删它、对象清理
//     作为事后动作 —— 失败就只剩孤儿对象，由对账兜底。
//   - GC 面对的是"回收存储"的批处理语义。先删行则一旦对象删失败就**没有行可用于
//     重试**（行没了），只能留下孤儿对象等人读报告。先删对象则相反：行还在，本轮标记
//     pending、下轮重试，直到对象真删掉才删行 —— 失败被自动修复，不需要人。
//
// 两个驱动的 Delete 对"键不存在"都是幂等的（Local 容忍 os.IsNotExist，S3
// RemoveObject 成功返回），所以重试安全。
func (g *ArtifactGC) RunOnce(now time.Time) (*GCReport, error) {
	rows, err := g.repo.FindExpired(now, g.batch)
	if err != nil {
		return nil, err
	}
	rep := &GCReport{CalledAt: now, Batch: g.batch, Scanned: len(rows)}

	for _, a := range rows {
		if g.store != nil {
			if derr := g.store.Delete(context.Background(), a.StorageKey); derr != nil {
				rep.ObjectsFailed++
				if len(rep.PendingSample) < MaxGCSample {
					rep.PendingSample = append(rep.PendingSample, a.StorageKey)
				}
				if merr := g.repo.MarkCleanupPending(a.ID); merr != nil {
					// 连标记都失败：本轮无法推进，但也不能吞 —— 行还在，下轮仍会被选中。
					applog.Warnf("artifact-gc: marking pending failed id=%s key=%s err=%v",
						a.ID, a.StorageKey, merr)
				}
				applog.Warnf("artifact-gc: object delete failed, row retained for retry id=%s component=%s key=%s err=%v",
					a.ID, a.ComponentID, a.StorageKey, derr)
				continue
			}
		}
		if derr := g.repo.Delete(a.ID); derr != nil {
			rep.RowsFailed++
			applog.Warnf("artifact-gc: metadata delete failed id=%s key=%s err=%v", a.ID, a.StorageKey, derr)
			continue
		}
		rep.Deleted++
	}
	rep.StaleUploads = g.sweepStaleUploads(now, rep)
	rep.TmpRemoved = g.sweepTmp()
	return rep, nil
}

// sweepStaleUploads removes rows stuck in uploading past the threshold and
// best-effort removes their (likely absent — FS Put renames atomically)
// objects. Order mirrors the GC pass: object first, then the row.
func (g *ArtifactGC) sweepStaleUploads(now time.Time, rep *GCReport) int {
	if g.stale == nil {
		return 0
	}
	cutoff := now.Add(-g.uploadStaleAfter)
	rows, err := g.stale.FindStaleUploads(cutoff, g.batch)
	if err != nil {
		applog.Warnf("artifact-gc: stale upload query failed: %v", err)
		return 0
	}
	removed := 0
	for _, a := range rows {
		if g.store != nil {
			if derr := g.store.Delete(context.Background(), a.StorageKey); derr != nil {
				applog.Warnf("artifact-gc: stale upload object delete failed id=%s key=%s err=%v",
					a.ID, a.StorageKey, derr)
				continue
			}
		}
		if derr := g.repo.Delete(a.ID); derr != nil {
			applog.Warnf("artifact-gc: stale upload row delete failed id=%s err=%v", a.ID, derr)
			continue
		}
		removed++
	}
	return removed
}

// sweepTmp removes staging residues from the live store's .tmp directory.
func (g *ArtifactGC) sweepTmp() int {
	if g.cleaner == nil {
		return 0
	}
	n, err := g.cleaner.CleanTmp(g.tmpMaxAge)
	if err != nil {
		applog.Warnf("artifact-gc: tmp sweep failed: %v", err)
		return 0
	}
	return n
}

// Run periodically collects until ctx is cancelled. A zero/negative interval
// **disables** the loop (returns at once) — 默认关闭：一个会删数据的作业不该由
// 一次部署悄悄打开。运维显式设置 ARTIFACT_GC_INTERVAL（秒）后才启用。
//
// gate 是多实例 leader 门控（nil = 不门控，单实例部署传 nil）：非 master 副本
// 静默跳过本趟，接管 master 后自动恢复。删除虽幂等（键不存在即成功），但多副本
// 并发扫描是纯浪费，且"对象先删、行后删"的窗口被并发趟次放大。
//
// 首轮不立即执行（与 reconciler 一致）：即便单批有界，让它挤在启动路径上也没有好处。
func (g *ArtifactGC) Run(ctx context.Context, interval time.Duration, gate func() bool) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if gate != nil && !gate() {
				continue // standby 实例静默跳过，接管后自动恢复
			}
			g.collectOnce(time.Now())
		}
	}
}

// collectOnce runs a pass and logs it. Failures are logged and swallowed: this is
// a housekeeping job, it must never take the hub down nor retry-storm. Anything
// it could not finish stays in the DB and is picked up next tick.
func (g *ArtifactGC) collectOnce(now time.Time) {
	rep, err := g.RunOnce(now)
	if err != nil {
		applog.Warnf("artifact-gc: pass failed: %v", err)
		return
	}
	if !rep.Failed() && rep.Deleted == 0 {
		applog.Infof("artifact-gc: nothing expired (scanned=%d batch=%d)", rep.Scanned, rep.Batch)
		return
	}
	applog.Infof("artifact-gc: scanned=%d deleted=%d objectsFailed=%d rowsFailed=%d pendingSample=%v",
		rep.Scanned, rep.Deleted, rep.ObjectsFailed, rep.RowsFailed, rep.PendingSample)
}
