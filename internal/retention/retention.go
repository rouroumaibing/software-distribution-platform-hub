// Package retention implements the data-lifecycle garbage collectors for data
// that has no retention today: audit logs, pipeline/task run logs (+ their
// task_run_logs chunks), and historical artifact versions. It mirrors the
// shape of artifact/service.GC (default-off, batched, failures logged-and-
// swallowed). Pure DB row deletions are bounded DELETEs; the artifact segment
// additionally deletes the storage objects first and keeps rows whose object
// deletion failed for the next pass.
//
// 设计要点（与 O-37 设计草案一致）：
//   - 默认全关：三个阈值任一 >0 才删对应数据类型；删数据的作业绝不由一次部署悄悄打开。
//   - 仅删「终态 + 超龄」的运行日志：非终态 run 一律不动，防误删进行中数据。
//   - 审计日志按 created_at 超龄删（合规长留，阈值通常最大）。
//   - 制品版本按「每 component 保留最新 N 个」滚删，避免历史版本无限堆积。
package retention

import (
	"context"
	"time"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
	"gorm.io/gorm"
)

// terminalPhases are the PipelineRun phases after which a run is immutable and
// safe to garbage-collect. Values mirror the runnerproto.PipelineRunPhase
// terminal set by referencing the constants, so a rename upstream surfaces
// here as a compile error instead of a silent GC miss. "Error" has no
// runnerproto constant; it is kept for rows written by older runners.
var terminalPhases = []string{
	string(runnerproto.PipelineRunSucceeded),
	string(runnerproto.PipelineRunFailed),
	string(runnerproto.PipelineRunCancelled),
	"Error",
}

// BlobDeleter is the delete-only object-store capability the artifact
// version GC needs (satisfied by the artifact storage drivers / Switchable).
// Nil means no object store is wired: rows are collected, blobs are left to
// the storage-level lifecycle.
type BlobDeleter interface {
	Delete(ctx context.Context, key string) error
}

// RetentionGC holds the DB handle and the three retention thresholds.
type RetentionGC struct {
	db *gorm.DB
	// blobs deletes the storage objects artifacts rows point at. Optional.
	blobs BlobDeleter

	// AuditLogDays: delete audit_logs older than N days. 0 = keep forever.
	AuditLogDays int
	// RunLogDays: delete terminal pipeline_runs/task_runs finished older than N
	// days. 0 = keep forever.
	RunLogDays int
	// ArtifactVersions: keep the latest N artifact rows per component, delete
	// the rest (oldest first). 0 = keep all.
	ArtifactVersions int

	// Batch bounds how many rows one DELETE touches (LIMIT). Zero falls back to
	// DefaultBatch. A housekeeping DELETE must not lock the table for seconds.
	Batch int
}

// DefaultBatch bounds a single retention DELETE.
const DefaultBatch = 1000

// NewRetentionGC builds the collector.
func NewRetentionGC(db *gorm.DB, auditDays, runDays, artifactVersions, batch int) *RetentionGC {
	if batch <= 0 {
		batch = DefaultBatch
	}
	return &RetentionGC{
		db:               db,
		AuditLogDays:     auditDays,
		RunLogDays:       runDays,
		ArtifactVersions: artifactVersions,
		Batch:            batch,
	}
}

// WithBlobDeleter wires the delete-only object-store capability used by the
// artifact version GC. Unwired, the GC still collects rows but leaves the
// storage objects in place.
func (g *RetentionGC) WithBlobDeleter(d BlobDeleter) *RetentionGC {
	g.blobs = d
	return g
}

// Disabled reports whether every threshold is off — the caller can skip even
// starting the loop.
func (g *RetentionGC) Disabled() bool {
	return g == nil || (g.AuditLogDays <= 0 && g.RunLogDays <= 0 && g.ArtifactVersions <= 0)
}

// Run periodically collects until ctx is cancelled. A zero/negative interval
// disables the loop.
func (g *RetentionGC) Run(ctx context.Context, interval time.Duration) {
	if g == nil || interval <= 0 || g.Disabled() {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.collectOnce(time.Now())
		}
	}
}

func (g *RetentionGC) collectOnce(now time.Time) {
	if g.db == nil {
		return
	}
	if g.AuditLogDays > 0 {
		cutoff := now.AddDate(0, 0, -g.AuditLogDays)
		res := g.db.Exec(
			`DELETE FROM audit_logs WHERE created_at < ? AND ctid IN (SELECT ctid FROM audit_logs WHERE created_at < ? LIMIT ?)`,
			cutoff, cutoff, g.Batch)
		if res.Error != nil {
			applog.Warnf("retention: audit-log GC failed: %v", res.Error)
		} else if res.RowsAffected > 0 {
			applog.Infof("retention: deleted %d audit_logs older than %d days", res.RowsAffected, g.AuditLogDays)
		}
	}
	if g.RunLogDays > 0 {
		cutoff := now.AddDate(0, 0, -g.RunLogDays)
		// 仅删终态 run；非终态（Pending/Running）一律不动。优先按 completion_time
		// 判龄，缺失时回退 updated_at，双保险防误删进行中运行。
		var prIDs []string
		g.db.Table("pipeline_runs").
			Where("phase IN ?", terminalPhases).
			Where("(completion_time IS NOT NULL AND completion_time < ?) OR (completion_time IS NULL AND updated_at < ?)", cutoff, cutoff).
			Limit(g.Batch).
			Pluck("id::text", &prIDs)
		if len(prIDs) > 0 {
			// task_run_logs 挂在 pipeline_run 下，随 run GC 一并清理；普通列 +
			// AutoMigrate 不产 FK cascade，漏掉即孤儿化。先于 run 行删除。
			if err := g.db.Exec("DELETE FROM task_run_logs WHERE pipeline_run_id = ANY(?)", prIDs).Error; err != nil {
				applog.Warnf("retention: task_run_log GC failed: %v", err)
			}
			if err := g.db.Exec("DELETE FROM task_runs WHERE pipeline_run_id = ANY(?)", prIDs).Error; err != nil {
				applog.Warnf("retention: task_run GC failed: %v", err)
			}
			res := g.db.Exec("DELETE FROM pipeline_runs WHERE id = ANY(?)", prIDs)
			if res.Error != nil {
				applog.Warnf("retention: pipeline_run GC failed: %v", res.Error)
			} else if res.RowsAffected > 0 {
				applog.Infof("retention: deleted %d terminal pipeline_runs older than %d days", res.RowsAffected, g.RunLogDays)
			}
		}
	}
	if g.ArtifactVersions > 0 {
		// 每 component 保留最新 N 个制品版本，其余（最旧）滚删。先取本批过期
		// 行的 storage key，对象删除先行：对象删成功的行才删 DB 行，失败的行
		// 留到下一轮重试。无对象存储能力时退化为纯行删（blob 交给存储侧生命周期）。
		type expiredArtifact struct {
			ID         string
			StorageKey string
		}
		var expired []expiredArtifact
		err := g.db.Raw(`
			SELECT id::text AS id, storage_key AS storage_key FROM (
				SELECT id, storage_key, ROW_NUMBER() OVER (
					PARTITION BY component_id ORDER BY created_at DESC
				) AS rn FROM artifacts
			) t WHERE rn > ? LIMIT ?`,
			g.ArtifactVersions, g.Batch).Scan(&expired).Error
		if err != nil {
			applog.Warnf("retention: artifact-version select failed: %v", err)
			return
		}
		collectible := make([]string, 0, len(expired))
		for _, row := range expired {
			if row.StorageKey == "" || g.blobs == nil {
				collectible = append(collectible, row.ID)
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := g.blobs.Delete(ctx, row.StorageKey)
			cancel()
			if err != nil {
				// 删除失败不阻塞批次：该行留到下一轮重试，其余照常收敛。
				applog.Warnf("retention: artifact blob delete failed (row kept for retry) key=%q: %v", row.StorageKey, err)
				continue
			}
			collectible = append(collectible, row.ID)
		}
		if len(collectible) == 0 {
			return
		}
		res := g.db.Exec("DELETE FROM artifacts WHERE id::text = ANY(?)", collectible)
		if res.Error != nil {
			applog.Warnf("retention: artifact-version GC failed: %v", res.Error)
		} else if res.RowsAffected > 0 {
			applog.Infof("retention: rolled %d artifact versions beyond latest %d/component", res.RowsAffected, g.ArtifactVersions)
		}
	}
}
