package service

import (
	"context"
	"sort"
	"time"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
)

// ArtifactReconciler is the orphan reconciliation for Artifact objects
// (backlog B-16 对账 / DELETE-CONTRACT §6.6-4 / object-storage-switch.md §11-4).
//
// 边界情形（归档任务刚上传完对象、DB 行还没落库，这一刻"有对象没行"完全
// 正常）由宽限期吸收：deleter 为 nil 时只报告；配置了 deleter 后，仅删除
// 落库失败已超过宽限期（默认 24h）的孤儿——在宽限期内的一律只报告。
// "少删"优于"多删"的基调不变（§6.5 决策 4），宽限期删除是设计文档 §11-4
// 的显式裁定：避免误删正在上传的文件，同时不让残留无限累积。
type ArtifactReconciler struct {
	db     StorageKeySource
	store  storage.Enumerator
	prefix string
	// maxObjects bounds the object listing. 0 用 DefaultMaxObjects。
	maxObjects int
	// maxSample bounds how many keys the report carries per side (counts stay
	// exact). 0 用 DefaultMaxSample。
	maxSample int
	// deleter 启用宽限期删除；nil = report-only（行为同此前）。
	deleter ObjectDeleter
	// grace 是孤儿从对象 mtime 起算的免删窗口。0 用 DefaultOrphanGrace。
	grace time.Duration
}

// DefaultOrphanGrace 是孤儿免删窗口默认值（§11-4 裁定的 24 小时）。
const DefaultOrphanGrace = 24 * time.Hour

// StorageKeySource is the DB side: every storage key the metadata believes in.
type StorageKeySource interface {
	ListStorageKeys() ([]string, error)
}

// Defaults for the listing bound and the per-side sample size. The bound exists
// so a multi-million-object bucket cannot exhaust the hub's memory during a
// background job; the sample exists so the log line stays readable while the
// **counts** remain exact.
const (
	DefaultMaxObjects = 100_000
	DefaultMaxSample  = 100
)

func NewArtifactReconciler(db StorageKeySource, store storage.Enumerator, prefix string) *ArtifactReconciler {
	return &ArtifactReconciler{db: db, store: store, prefix: prefix,
		maxObjects: DefaultMaxObjects, maxSample: DefaultMaxSample}
}

// WithDeletion enables grace-period orphan deletion. Without it the
// reconciler stays report-only. 链式返回自身，便于 wire 处条件启用。
func (r *ArtifactReconciler) WithDeletion(d ObjectDeleter, grace time.Duration) *ArtifactReconciler {
	r.deleter = d
	r.grace = grace
	return r
}

// ReconciliationReport is the outcome of one pass.
type ReconciliationReport struct {
	CheckedAt time.Time `json:"checkedAt"`
	Prefix    string    `json:"prefix,omitempty"`
	// DBKeys / ObjectKeys are the two sides' sizes.
	DBKeys     int `json:"dbKeys"`
	ObjectKeys int `json:"objectKeys"`
	// MissingObjects: DB row exists, object absent — a下载必然 404 的制品。
	MissingObjects int `json:"missingObjects"`
	// OrphanObjects: object exists, no DB row — 不可达的残留对象（含本趟已删的）。
	OrphanObjects int `json:"orphanObjects"`
	// OrphansDeleted / OrphansInGrace / OrphansFailed 是宽限期删除的三向
	// 计数（deleter 未配置时恒 0/OrphanObjects/0）：删掉的、仍在宽限期内
	// 保留观察的、删除调用失败的（下趟重试）。总和 = OrphanObjects。
	OrphansDeleted int      `json:"orphansDeleted"`
	OrphansInGrace int      `json:"orphansInGrace"`
	OrphansFailed  int      `json:"orphansFailed"`
	MissingSample  []string `json:"missingSample,omitempty"`
	OrphanSample   []string `json:"orphanSample,omitempty"`
	DeletedSample  []string `json:"deletedSample,omitempty"`
	// Truncated is true when the object listing hit the bound, so the report
	// covers only a prefix of the store. 报告里必须显式说明，否则读者会以为
	// 这是一次完整对账。
	Truncated bool `json:"truncated"`
}

// Clean reports whether the pass found nothing to look at.
func (r ReconciliationReport) Clean() bool {
	return r.MissingObjects == 0 && r.OrphanObjects == 0
}

// DiffStorageKeys is the **pure** core: given the two sorted/unsorted key
// lists it returns the two sides' differences, each in ascending order.
// No DB, no store, no clock — so the comparison rules are unit-testable on
// their own (与 pipeline 的 DiffSnapshots 同一手法).
//
// 空字符串 key 被忽略：它不可能是合法存储键（ValidateKey 已拒绝），出现即代表
// 数据损坏，把它当键参与比对只会产生一条噪音行。
func DiffStorageKeys(dbKeys, objectKeys []string) (missing, orphan []string) {
	inDB := make(map[string]struct{}, len(dbKeys))
	for _, k := range dbKeys {
		if k == "" {
			continue
		}
		inDB[k] = struct{}{}
	}
	inStore := make(map[string]struct{}, len(objectKeys))
	for _, k := range objectKeys {
		if k == "" {
			continue
		}
		inStore[k] = struct{}{}
	}

	missing = make([]string, 0)
	for k := range inDB {
		if _, ok := inStore[k]; !ok {
			missing = append(missing, k)
		}
	}
	orphan = make([]string, 0)
	for k := range inStore {
		if _, ok := inDB[k]; !ok {
			orphan = append(orphan, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(orphan)
	return missing, orphan
}

// RunOnce performs one reconciliation pass.
func (r *ArtifactReconciler) RunOnce(now time.Time) (*ReconciliationReport, error) {
	limit := r.maxObjects
	if limit <= 0 {
		limit = DefaultMaxObjects
	}
	objects, truncated, err := r.store.ListObjects(r.prefix, limit)
	if err != nil {
		return nil, err
	}
	dbKeys, err := r.db.ListStorageKeys()
	if err != nil {
		return nil, err
	}

	objectKeys := make([]string, 0, len(objects))
	modTimes := make(map[string]time.Time, len(objects))
	for _, o := range objects {
		objectKeys = append(objectKeys, o.Key)
		modTimes[o.Key] = o.ModTime
	}
	missing, orphan := DiffStorageKeys(dbKeys, objectKeys)

	sample := r.maxSample
	if sample <= 0 {
		sample = DefaultMaxSample
	}
	grace := r.grace
	if grace <= 0 {
		grace = DefaultOrphanGrace
	}
	rep := &ReconciliationReport{
		CheckedAt:      now,
		Prefix:         r.prefix,
		DBKeys:         len(dbKeys),
		ObjectKeys:     len(objectKeys),
		MissingObjects: len(missing),
		OrphanObjects:  len(orphan),
		MissingSample:  capList(missing, sample),
		Truncated:      truncated,
	}

	// 宽限期删除（§11-4）：只删 mtime 早于 now-grace 的孤儿；mtime 未知
	// （驱动未填）一律视为在宽限期内——"不知道多老"绝不构成删除理由。
	deleted := make([]string, 0)
	inGrace := make([]string, 0)
	for _, k := range orphan {
		mt, ok := modTimes[k]
		if r.deleter == nil || !ok || mt.IsZero() || now.Sub(mt) < grace {
			inGrace = append(inGrace, k)
			continue
		}
		if derr := r.deleter.Delete(context.Background(), k); derr != nil {
			rep.OrphansFailed++
			inGrace = append(inGrace, k) // 删失败的留在观察清单里，下趟重试
			continue
		}
		rep.OrphansDeleted++
		deleted = append(deleted, k)
	}
	rep.OrphansInGrace = len(inGrace)
	rep.OrphanSample = capList(inGrace, sample)
	rep.DeletedSample = capList(deleted, sample)
	return rep, nil
}

func capList(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return in[:n]
}

// Run periodically reconciles until ctx is cancelled. A zero/negative interval
// **disables** the loop (returns at once) — 默认关闭，因为列出整个桶的成本随
// 存储规模线性增长，不该由一次部署悄悄打开；运维显式设置
// ARTIFACT_RECONCILE_INTERVAL（秒，如 86400）后才启用。
//
// gate 是多实例 leader 门控（nil = 不门控，单实例部署传 nil）：非 master 副本
// 静默跳过本趟，接管 master 后自动恢复。没有门控时每个副本都会对整个对象存储
// 做全量对账——幂等但纯浪费，且多副本日志互相交错难以阅读。
//
// 首轮不立即执行：与 BindingReaper.Run 不同 —— 那里跑的是几条 SQL，这里可能扫
// 整个对象存储，放在启动路径上会拖慢 hub 就绪。
func (r *ArtifactReconciler) Run(ctx context.Context, interval time.Duration, gate func() bool) {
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
			r.reportOnce(time.Now())
		}
	}
}

// reportOnce runs a pass and logs the result. A failure is logged and swallowed:
// the job is observational, it must never take the hub down or retry-storm.
func (r *ArtifactReconciler) reportOnce(now time.Time) {
	rep, err := r.RunOnce(now)
	if err != nil {
		applog.Warnf("artifact-reconcile: pass failed: %v", err)
		return
	}
	if rep.Clean() {
		applog.Infof("artifact-reconcile: clean dbKeys=%d objectKeys=%d truncated=%v",
			rep.DBKeys, rep.ObjectKeys, rep.Truncated)
		return
	}
	if r.deleter == nil {
		// report-only 模式（§6.5 决策 4）。清单交给运维按需处理。
		applog.Warnf("artifact-reconcile: orphans found missing=%d orphan=%d dbKeys=%d objectKeys=%d truncated=%v missingSample=%v orphanSample=%v",
			rep.MissingObjects, rep.OrphanObjects, rep.DBKeys, rep.ObjectKeys, rep.Truncated,
			rep.MissingSample, rep.OrphanSample)
		return
	}
	// 宽限期删除模式（§11-4）：删超宽限期孤儿，宽限期内只报告。
	applog.Warnf("artifact-reconcile: missing=%d orphan=%d deleted=%d inGrace=%d deleteFailed=%d dbKeys=%d objectKeys=%d truncated=%v missingSample=%v orphanSample=%v",
		rep.MissingObjects, rep.OrphanObjects, rep.OrphansDeleted, rep.OrphansInGrace, rep.OrphansFailed,
		rep.DBKeys, rep.ObjectKeys, rep.Truncated, rep.MissingSample, rep.OrphanSample)
}
