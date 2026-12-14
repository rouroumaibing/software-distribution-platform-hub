package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

type PipelineRunRepository struct {
	*common.Repository[models.PipelineRun]
}

func NewPipelineRunRepository(db *gorm.DB) *PipelineRunRepository {
	return &PipelineRunRepository{common.NewRepository[models.PipelineRun](db)}
}

func (r *PipelineRunRepository) FindByPipelineID(pipelineID uuid.UUID, p common.Pagination) ([]models.PipelineRun, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB {
		return db.Where("pipeline_id = ?", pipelineID).Order("created_at desc")
	})
}

// PipelineIDOf returns the pipeline a run belongs to, for building deep-links
// (通知中心把待审批项指向运行详情页).
func (r *PipelineRunRepository) PipelineIDOf(ctx context.Context, runID uuid.UUID) (uuid.UUID, error) {
	// 先扫 string 再 Parse：uuid.UUID 是 [16]uint8 数组，database/sql 无法把
	// uuid 列的字符串值直接 Scan 进去（"converting driver.Value type string
	// ... to a uint8: value out of range"）——run-scoped 制品上传曾因此 404。
	var raw string
	err := r.DB.WithContext(ctx).Table("pipeline_runs").Select("pipeline_id").Where("id = ?", runID).Scan(&raw).Error
	if err != nil {
		return uuid.Nil, err
	}
	pid, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, err
	}
	return pid, nil
}

// FindAll lists runs across all pipelines (Run Center). All filters are
// optional; the zero value on any dimension means "no filter".
//   - phase:        exact match on the run phase (e.g. "Failed", "Running")
//   - componentID:  only runs whose pipeline belongs to this component
//   - createdAfter: only runs created at/after this time (STATUS §2 #15 运行时间窗过滤)
//
// componentID 存在的理由与 CountActiveByComponent 同一手法：流水线列表的
// 「最近运行」一列需要"该组件下所有流水线的运行，按时间倒序取头几条"，一次查询
// 就能在客户端按 pipeline_id 分组取最新，避免对每条流水线各发一次请求（N+1）。
// JOIN 而非 EXISTS：两张表都是软删，JOIN 与既有聚合查询保持同一写法。
func (r *PipelineRunRepository) FindAll(p common.Pagination, phase string, componentID uuid.UUID, orgIDs []uuid.UUID, createdAfter *time.Time, triggeredBy, assignee, subject string) ([]models.PipelineRun, int64, error) {
	return r.List(p, func(db *gorm.DB) *gorm.DB {
		if componentID != uuid.Nil {
			db = db.Joins("JOIN pipelines p ON p.id = pipeline_runs.pipeline_id").
				Where("p.component_id = ? AND p.deleted_at IS NULL", componentID)
		}
		// 组织可见域（#2 收口）：反规范化 org_id 有索引，直接 IN 过滤无 JOIN。
		// nil = 平台管理员全量；空集已由 service 层短路，不会到达这里。
		if len(orgIDs) > 0 {
			db = db.Where("pipeline_runs.org_id IN ?", orgIDs)
		}
		if phase != "" {
			db = db.Where("pipeline_runs.phase = ?", phase)
		}
		if createdAfter != nil {
			db = db.Where("pipeline_runs.created_at >= ?", *createdAfter)
		}
		if triggeredBy != "" {
			db = db.Where("pipeline_runs.triggered_by = ?", triggeredBy)
		}
		// assignee=me（N-2 收口）：EXISTS 而非 JOIN —— 一个 run 可有多条审批记录，
		// JOIN 会产生重复行。内层谓词与 ListCenter("pending") 共用 assigneePendingClause，
		// 两处行为差异 = 缺陷（plans/ASSIGNEE-ME-PENDING-APPROVAL-2026-12-09.md §4.1）。
		if assignee == "me" && subject != "" {
			clause, args := assigneePendingClause(subject)
			db = db.Where("EXISTS (SELECT 1 FROM pipeline_approvals pa WHERE pa.run_id = pipeline_runs.id AND pa.status = 'Pending' AND "+clause+")", args...)
		}
		return db.Order("pipeline_runs.created_at desc")
	})
}

// GetByCRNameTarget finds a run by its in-cluster CR name + owning target,
// used when a Runner reports status back over the gateway.
func (r *PipelineRunRepository) GetByCRNameTarget(crName string, targetID uuid.UUID) (*models.PipelineRun, error) {
	var run models.PipelineRun
	if err := r.DB.First(&run, "cr_name = ? AND target_id = ?", crName, targetID).Error; err != nil {
		return nil, err
	}
	return &run, nil
}

// CountByPipeline returns how many PipelineRun rows reference a pipeline, used
// by the pipeline service to block deletion while run history still exists.
func (r *PipelineRunRepository) CountByPipeline(pipelineID uuid.UUID) (int64, error) {
	var n int64
	if err := r.DB.Model(&models.PipelineRun{}).Where("pipeline_id = ?", pipelineID).Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// CountActiveByPipeline counts runs in one of the given phases for a pipeline.
// empty phases → 0 (caller must pass a non-empty set, e.g. active phases).
func (r *PipelineRunRepository) CountActiveByPipeline(pipelineID uuid.UUID, phases []string) (int64, error) {
	if len(phases) == 0 {
		return 0, nil
	}
	var n int64
	if err := r.DB.Model(&models.PipelineRun{}).
		Where("pipeline_id = ? AND phase IN ?", pipelineID, phases).
		Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// CountActiveByComponent counts active runs under any pipeline of a component.
func (r *PipelineRunRepository) CountActiveByComponent(componentID uuid.UUID, phases []string) (int64, error) {
	if len(phases) == 0 {
		return 0, nil
	}
	var n int64
	if err := r.DB.Model(&models.PipelineRun{}).
		Joins("JOIN pipelines p ON p.id = pipeline_runs.pipeline_id").
		Where("p.component_id = ? AND pipeline_runs.phase IN ?", componentID, phases).
		Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// CountActiveByService counts active runs under any component of a service
// (joins components → pipelines → runs).
func (r *PipelineRunRepository) CountActiveByService(serviceID uuid.UUID, phases []string) (int64, error) {
	return countActiveByService(r.DB, serviceID, phases)
}

// CountActiveByComponentTx 是 CountActiveByComponent 的事务视图：在调用方传入的
// tx 上计数，用于把"无活跃运行"判定收进级联删除同一事务（关闭 DELETE-CONTRACT
// §1.3 的并发插入绕过窗口）。
func (r *PipelineRunRepository) CountActiveByComponentTx(tx *gorm.DB, componentID uuid.UUID, phases []string) (int64, error) {
	return countActiveByComponent(tx, componentID, phases)
}

// CountActiveByServiceTx 是 CountActiveByService 的事务视图，用途同上。
func (r *PipelineRunRepository) CountActiveByServiceTx(tx *gorm.DB, serviceID uuid.UUID, phases []string) (int64, error) {
	return countActiveByService(tx, serviceID, phases)
}

func countActiveByComponent(db *gorm.DB, componentID uuid.UUID, phases []string) (int64, error) {
	if len(phases) == 0 {
		return 0, nil
	}
	var n int64
	if err := db.Model(&models.PipelineRun{}).
		Joins("JOIN pipelines p ON p.id = pipeline_runs.pipeline_id").
		Where("p.component_id = ? AND pipeline_runs.phase IN ?", componentID, phases).
		Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

func countActiveByService(db *gorm.DB, serviceID uuid.UUID, phases []string) (int64, error) {
	if len(phases) == 0 {
		return 0, nil
	}
	var n int64
	if err := db.Model(&models.PipelineRun{}).
		Joins("JOIN pipelines p ON p.id = pipeline_runs.pipeline_id").
		Joins("JOIN components c ON c.id = p.component_id").
		Where("c.service_id = ? AND pipeline_runs.phase IN ?", serviceID, phases).
		Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// FindTimedOut returns non-terminal runs whose O-39 run-level timeout has
// elapsed as of now: timeout_seconds>0 and
// COALESCE(start_time, created_at) + timeout_seconds < now(), excluding any
// terminal phase. The hub background ticker marks each one failed.
//
// 用 COALESCE(start_time, created_at) 同时覆盖"已启动但卡死"与"从未启动、卡在
// Pending（target 离线）"两种长尾 —— 二者都占用 target/配额，都应被超时回收。
func (r *PipelineRunRepository) FindTimedOut(now time.Time) ([]models.PipelineRun, error) {
	const terminal = "('Succeeded','Failed','Error','Cancelled','Canceled')"
	var runs []models.PipelineRun
	err := r.DB.
		Where("timeout_seconds > 0").
		Where("phase NOT IN "+terminal).
		Where("COALESCE(start_time, created_at) + make_interval(secs => timeout_seconds) < ?", now).
		Find(&runs).Error
	if err != nil {
		return nil, err
	}
	return runs, nil
}

// FindQueued returns O-41 PendingQueue runs, oldest first, so the background
// sweep can promote them to Pending as capacity frees. limit<=0 means unbounded.
func (r *PipelineRunRepository) FindQueued(limit int) ([]models.PipelineRun, error) {
	var runs []models.PipelineRun
	q := r.DB.Where("phase = ?", "PendingQueue").Order("created_at asc")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Find(&runs).Error; err != nil {
		return nil, err
	}
	return runs, nil
}
