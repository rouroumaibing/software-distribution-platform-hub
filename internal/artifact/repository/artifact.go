package repository

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

type ArtifactRepository struct {
	*common.Repository[models.Artifact]
}

func NewArtifactRepository(db *gorm.DB) *ArtifactRepository {
	return &ArtifactRepository{common.NewRepository[models.Artifact](db)}
}

// liveForComponent is the **listing** predicate. It hides
// CleanupStatePendingDeletion rows: those are logically deleted (expired, with
// object removal still outstanding) and only retained so the GC can retry.
// Listing them would offer a download the GC is trying to remove. It also
// hides UploadStatusUploading rows: their object may be half-written, and
// offering them is a lie (two-phase upload, object-storage-switch.md §8).
//
// It is a package-level func rather than an inline closure so the query shape can
// be pinned by a DryRun test — the asymmetry with expiredQuery below is the kind
// of thing that breaks silently.
func liveForComponent(db *gorm.DB, componentID uuid.UUID) *gorm.DB {
	return db.Model(&models.Artifact{}).
		Where("component_id = ? AND cleanup_state <> ? AND upload_status = ?",
			componentID, models.CleanupStatePendingDeletion, models.UploadStatusReady).
		Order("created_at desc")
}

func (r *ArtifactRepository) FindByComponentID(componentID uuid.UUID, p common.Pagination) ([]models.Artifact, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB { return liveForComponent(db, componentID) })
}

// defaultDeployableVersionFetchCap bounds how many rows ListDeployableVersions
// reads before de-duplicating by version in Go. It is intentionally larger than
// the display limit so that a component with many artifacts spread across few
// versions still surfaces every distinct version; see ListDeployableVersions.
const defaultDeployableVersionFetchCap = 2000

// ListDeployableVersions returns one representative artifact per distinct version
// for the component, using the **live** predicate (excludes pending_deletion) so
// a version mid-cleanup is never offered as a rollback target (O-38).
//
// 去重放在 Go 侧而非 SQL：每个版本"最近一条"在 DB 层要么靠 Postgres 专有
// DISTINCT ON、要么靠嵌套子查询，都会把单测绑死到具体方言。组件版本数是有界的，
// 拉取 created_at desc 后按 version 保留首条（=最新）即可，简单且方言无关。
func (r *ArtifactRepository) ListDeployableVersions(componentID uuid.UUID, limit int) ([]models.Artifact, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []models.Artifact
	if err := liveForComponent(r.DB, componentID).
		Order("created_at desc").
		Limit(defaultDeployableVersionFetchCap).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(rows))
	out := make([]models.Artifact, 0, len(rows))
	for _, a := range rows {
		if seen[a.Version] {
			continue
		}
		seen[a.Version] = true
		out = append(out, a)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ArtifactSearchFilter is the §6.2 跨组件检索的过滤参数。零值字段不进谓词。
type ArtifactSearchFilter struct {
	Name         string // 版本 ILIKE（复用字段：检索主键是 version；名称=storage key 尾段）
	Version      string
	ComponentID  uuid.UUID
	ArtifactType string
	Since        *time.Time
	Until        *time.Time
	ScanStatus   string
	Signed       *bool
}

// Search 跨组件制品检索（§6.2）：同一 live 谓词（排除 pending_deletion）+
// 可选过滤。DryRun 形状由 findQuery 钉住。
func (r *ArtifactRepository) Search(f ArtifactSearchFilter, p common.Pagination) ([]models.Artifact, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB {
		q := db.Model(&models.Artifact{}).
			Where("cleanup_state <> ? AND upload_status = ?",
				models.CleanupStatePendingDeletion, models.UploadStatusReady)
		if f.Name != "" {
			q = q.Where("storage_key ILIKE ?", "%"+common.EscapeLike(f.Name)+"%")
		}
		if f.Version != "" {
			q = q.Where("version ILIKE ?", "%"+common.EscapeLike(f.Version)+"%")
		}
		if f.ComponentID != uuid.Nil {
			q = q.Where("component_id = ?", f.ComponentID)
		}
		if f.ArtifactType != "" {
			q = q.Where("artifact_type = ?", f.ArtifactType)
		}
		if f.Since != nil {
			q = q.Where("created_at >= ?", *f.Since)
		}
		if f.Until != nil {
			q = q.Where("created_at <= ?", *f.Until)
		}
		if f.ScanStatus != "" {
			q = q.Where("scan_status = ?", f.ScanStatus)
		}
		if f.Signed != nil {
			q = q.Where("signed = ?", *f.Signed)
		}
		return q.Order("created_at desc")
	})
}

// ApplyScanResult upserts the §6.2 安全扫描字段（幂等：以最后一次回写为准）。
func (r *ArtifactRepository) ApplyScanResult(id uuid.UUID, up map[string]any) error {
	return r.DB.Model(&models.Artifact{}).Where("id = ?", id).Updates(up).Error
}

// ExistsByComponentAndKey reports whether a live (non-cleanup-pending) row
// already registers this storage key for the component. G-14: ApplyStatus
// callbacks fire once per status update, so RegisterProduced needs an
// idempotency probe or every Succeeded re-report inserts a duplicate row
// (2026-09-26 实测：一个 run 重复登记 7 行).
func (r *ArtifactRepository) ExistsByComponentAndKey(componentID uuid.UUID, key string) (bool, error) {
	var n int64
	err := r.DB.Model(&models.Artifact{}).
		Where("component_id = ? AND storage_key = ?", componentID, key).
		Count(&n).Error
	return n > 0, err
}

// expiredQuery is the **GC** predicate: rows whose retention has lapsed, oldest
// first, bounded by limit.
//
// 刻意**不**过滤 CleanupStatePendingDeletion —— 那些行正是上一轮"对象删失败"留下的，
// 本轮的职责就是重试。把过期查询写成与列表查询同样的谓词，重试就**永远不会发生**
// （而这恰好是 cleanup_state 存在的唯一理由）。两个谓词必须不同，这条由 DryRun
// 测试逐字钉住。
func (r *ArtifactRepository) expiredQuery(now time.Time, limit int) *gorm.DB {
	q := r.DB.Model(&models.Artifact{}).
		Where("expires_at IS NOT NULL AND expires_at < ?", now).
		Order("expires_at asc")
	if limit > 0 {
		q = q.Limit(limit)
	}
	return q
}

// FindExpired returns up to limit expired artifacts for the retention GC
// (backlog B-16: 让 `expires_at` 真正生效).
func (r *ArtifactRepository) FindExpired(now time.Time, limit int) ([]models.Artifact, error) {
	var out []models.Artifact
	if err := r.expiredQuery(now, limit).Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// MarkCleanupPending records that the object could not be removed, so the next
// GC pass retries this row. It is the durable counterpart of the warning logged
// by ArtifactService.Delete — a log line dies with the process, this does not.
func (r *ArtifactRepository) MarkCleanupPending(id uuid.UUID) error {
	return r.DB.Model(&models.Artifact{}).
		Where("id = ?", id).
		Update("cleanup_state", models.CleanupStatePendingDeletion).Error
}

// ListStorageKeys returns every artifact's storage key, ordered, for the
// periodic orphan reconciliation job (backlog B-16 对账).
//
// 刻意**不**过滤 `expires_at`，也**不**过滤 `cleanup_state`：已过期（或对象删失败）
// 但对象仍在的行，同样是"DB 有、对象也还在"的正常状态。把它排除在外会让对账把这
// 类行误报成"缺对象"，并把它们**仍在存储里的对象**误报成"孤儿"。对账只回答"两边
// 集合差在哪"，判断留给人。
func (r *ArtifactRepository) ListStorageKeys() ([]string, error) {
	var keys []string
	err := r.DB.Model(&models.Artifact{}).Order("storage_key asc").Pluck("storage_key", &keys).Error
	return keys, err
}

// FindStaleUploads returns rows stuck in the uploading phase older than the
// cutoff, oldest first — GC pass #2's input (a crashed upload must not leak
// its row forever). Bounded like FindExpired.
func (r *ArtifactRepository) FindStaleUploads(cutoff time.Time, limit int) ([]models.Artifact, error) {
	var out []models.Artifact
	q := r.DB.Model(&models.Artifact{}).
		Where("upload_status = ? AND created_at < ?", models.UploadStatusUploading, cutoff).
		Order("created_at asc")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// CompleteUpload flips a row to ready and records the byte-plane metadata
// (size / sha256) captured by the store during Put.
func (r *ArtifactRepository) CompleteUpload(id uuid.UUID, sizeBytes int64, checksum string) error {
	return r.DB.Model(&models.Artifact{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"upload_status": models.UploadStatusReady,
			"size_bytes":    sizeBytes,
			"checksum":      checksum,
		}).Error
}
