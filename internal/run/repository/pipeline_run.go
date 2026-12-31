package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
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

// ParamsOf returns the run's params JSON (the VERSION-param source for
// artifact versioning, hub#99). Scans into string first, then converts —
// the same discipline as PipelineIDOf: the sqlite driver hands a TEXT column
// back as a Go string, and scanning that straight into []byte fails with
// "converting driver.Value type string to a uint8".
func (r *PipelineRunRepository) ParamsOf(ctx context.Context, runID uuid.UUID) (datatypes.JSON, error) {
	var raw string
	err := r.DB.WithContext(ctx).Table("pipeline_runs").Select("params").Where("id = ?", runID).Scan(&raw).Error
	if err != nil {
		return nil, err
	}
	return datatypes.JSON(raw), nil
}

// RunFilter is the optional-filter bundle for FindAll. Every field is zero =
// "no filter on this dimension", except OrgIDs which is tri-state:
// nil = platform-admin full scope; non-empty = IN filter; empty non-nil =
// no visible runs (short-circuited by the service layer, never reaches SQL).
// RunListRow is one row of the Run Center list: the run plus the names of
// its ownership chain, JOINed server-side so the console needs no second
// lookup to render pipeline / component / service / org. Names are display
// snapshots at read time — the authoritative rows stay pipelines / components /
// services / orgs.
type RunListRow struct {
	models.PipelineRun
	PipelineName  string    `json:"pipelineName"`
	ComponentID   uuid.UUID `json:"componentId"`
	ComponentName string    `json:"componentName"`
	ComponentKey  string    `json:"componentKey"`
	ServiceID     uuid.UUID `json:"serviceId"`
	ServiceName   string    `json:"serviceName"`
	OrgName       string    `json:"orgName"`
}

// RunFilter is the shared filter vocabulary of the run list and its
// component facet endpoint. All fields are optional; zero value = no filter.
type RunFilter struct {
	Phase        string
	ComponentID  uuid.UUID
	OrgIDs       []uuid.UUID
	CreatedAfter *time.Time
	TriggeredBy  string
	Assignee     string
	Subject      string
}

// runOwnershipJoins resolves pipeline → component → service → org for a run
// row. Every table is soft-deleted, so each JOIN carries deleted_at IS NULL.
// Soft-deleted owners yield NULL names; the row still lists (the run is the
// record), callers render a placeholder.
func runOwnershipJoins(db *gorm.DB) *gorm.DB {
	return db.
		Joins("JOIN pipelines p ON p.id = pipeline_runs.pipeline_id AND p.deleted_at IS NULL").
		Joins("LEFT JOIN components c ON c.id = p.component_id AND c.deleted_at IS NULL").
		Joins("LEFT JOIN services s ON s.id = c.service_id AND s.deleted_at IS NULL").
		Joins("LEFT JOIN service_groups sg ON sg.id = s.service_group_id").
		Joins("LEFT JOIN orgs o ON o.id = sg.org_id AND o.deleted_at IS NULL")
}

const runOwnershipColumns = "pipeline_runs.*, p.name AS pipeline_name, " +
	"COALESCE(c.id, '00000000-0000-0000-0000-000000000000'::uuid) AS component_id, " +
	"COALESCE(c.name, '') AS component_name, COALESCE(c.key, '') AS component_key, " +
	"COALESCE(s.id, '00000000-0000-0000-0000-000000000000'::uuid) AS service_id, " +
	"COALESCE(s.name, '') AS service_name, COALESCE(o.name, '') AS org_name"

// applyRunFilter is the single filter builder shared by FindAll and
// FacetComponents — the facet dropdown must be computed over exactly the
// rows the list would return, so the two can never drift apart.
//
//   - phase:        exact match on the run phase (e.g. "Failed", "Running")
//   - componentID:  only runs whose pipeline belongs to this component
//   - orgIDs:       visibility scope (nil = platform admin, unfiltered)
//   - createdAfter: only runs created at/after this time (STATUS §2 #15 运行时间窗过滤)
func applyRunFilter(db *gorm.DB, f RunFilter) *gorm.DB {
	if f.ComponentID != uuid.Nil {
		db = db.Where("p.component_id = ?", f.ComponentID)
	}
	// 组织可见域（#2 收口）：反规范化 org_id 有索引，直接 IN 过滤无 JOIN。
	// nil = 平台管理员全量；空集已由 service 层短路，不会到达这里。
	if len(f.OrgIDs) > 0 {
		db = db.Where("pipeline_runs.org_id IN ?", f.OrgIDs)
	}
	if f.Phase != "" {
		db = db.Where("pipeline_runs.phase = ?", f.Phase)
	}
	if f.CreatedAfter != nil {
		db = db.Where("pipeline_runs.created_at >= ?", *f.CreatedAfter)
	}
	if f.TriggeredBy != "" {
		db = db.Where("pipeline_runs.triggered_by = ?", f.TriggeredBy)
	}
	// assignee=me（N-2 收口）：EXISTS 而非 JOIN —— 一个 run 可有多条审批记录，
	// JOIN 会产生重复行。内层谓词与 ListCenter("pending") 共用 assigneePendingClause，
	// 两处行为差异 = 缺陷（plans/ASSIGNEE-ME-PENDING-APPROVAL-2026-12-09.md §4.1）。
	if f.Assignee == "me" && f.Subject != "" {
		clause, args := assigneePendingClause(f.Subject)
		db = db.Where("EXISTS (SELECT 1 FROM pipeline_approvals pa WHERE pa.run_id = pipeline_runs.id AND pa.status = 'Pending' AND "+clause+")", args...)
	}
	return db
}

// FindAll lists runs across all pipelines (Run Center) with their ownership
// names. See applyRunFilter for the filter semantics.
//
// A zero-row page is returned as a non-nil empty slice: GORM's Scan does not
// allocate the destination on zero rows, so a nil slice would reach the JSON
// envelope as `"items": null` and break the console's `T[]` list contract.
func (r *PipelineRunRepository) FindAll(p common.Pagination, f RunFilter) ([]RunListRow, int64, error) {
	rows := []RunListRow{}
	var total int64
	base := func(db *gorm.DB) *gorm.DB { return applyRunFilter(runOwnershipJoins(db), f) }
	if err := base(r.DB.Model(&models.PipelineRun{})).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if err := base(r.DB.Model(&models.PipelineRun{})).
		Select(runOwnershipColumns).
		Order("pipeline_runs.created_at desc").
		Offset(p.Offset()).Limit(p.Limit()).
		Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// ComponentFacet is one entry of the run-center component dropdown.
type ComponentFacet struct {
	ComponentID   uuid.UUID `json:"componentId"`
	ComponentName string    `json:"componentName"`
	ServiceID     uuid.UUID `json:"serviceId"`
	ServiceName   string    `json:"serviceName"`
	OrgID         uuid.UUID `json:"orgId"`
	OrgName       string    `json:"orgName"`
}

// FacetComponents returns the distinct components that have at least one run
// matching the filter — the dropdown offers exactly what the list can show,
// so a user never picks a component that yields an empty page. ComponentID is
// deliberately ignored here (it would collapse the dropdown to one entry).
//
// GROUP BY rather than SELECT DISTINCT: PostgreSQL requires every ORDER BY
// expression of a DISTINCT query to appear in the select list, and the
// display names are what we sort by.
//
// Zero matches are returned as a non-nil empty slice (same reason as FindAll:
// GORM's Scan leaves a nil destination on zero rows, which would serialize as
// `"items": null`).
func (r *PipelineRunRepository) FacetComponents(f RunFilter) ([]ComponentFacet, error) {
	f.ComponentID = uuid.Nil
	cols := "COALESCE(c.id, '00000000-0000-0000-0000-000000000000'::uuid) AS component_id, " +
		"COALESCE(c.name, '') AS component_name, " +
		"COALESCE(s.id, '00000000-0000-0000-0000-000000000000'::uuid) AS service_id, " +
		"COALESCE(s.name, '') AS service_name, " +
		"COALESCE(pipeline_runs.org_id, '00000000-0000-0000-0000-000000000000'::uuid) AS org_id, " +
		"COALESCE(o.name, '') AS org_name"
	group := "COALESCE(c.id, '00000000-0000-0000-0000-000000000000'::uuid), COALESCE(c.name, ''), " +
		"COALESCE(s.id, '00000000-0000-0000-0000-000000000000'::uuid), COALESCE(s.name, ''), " +
		"COALESCE(pipeline_runs.org_id, '00000000-0000-0000-0000-000000000000'::uuid), COALESCE(o.name, '')"
	rows := []ComponentFacet{}
	err := applyRunFilter(runOwnershipJoins(r.DB.Model(&models.PipelineRun{})), f).
		Select(cols).Group(group).
		Order("org_name, service_name, component_name").
		Scan(&rows).Error
	return rows, err
}

// GetByCRNameEnvironment finds a run by its in-cluster CR name + owning
// environment (hub#117), used when exec reports status back over the gateway.
// Backed by idx_pipeline_runs_cr_env (cr_name, environment_id).
func (r *PipelineRunRepository) GetByCRNameEnvironment(crName string, environmentID uuid.UUID) (*models.PipelineRun, error) {
	var run models.PipelineRun
	if err := r.DB.First(&run, "cr_name = ? AND environment_id = ?", crName, environmentID).Error; err != nil {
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
	return countActiveByPipeline(r.DB, pipelineID, phases)
}

func countActiveByPipeline(db *gorm.DB, pipelineID uuid.UUID, phases []string) (int64, error) {
	if len(phases) == 0 {
		return 0, nil
	}
	var n int64
	if err := db.Model(&models.PipelineRun{}).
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
// elapsed as of now, excluding any terminal phase. The effective timeout is
// timeout_seconds when > 0 and defaultTimeout when timeout_seconds = 0
// (hub#105: a zero never means "never time out" — the exec model has no
// liveness signal for a run whose container died, so an unbounded run would
// hold Running forever). The hub background ticker marks each one failed.
//
// 用 COALESCE(start_time, created_at) 同时覆盖"已启动但卡死"与"从未启动、卡在
// Pending（target 离线）"两种长尾 —— 二者都占用 target/配额，都应被超时回收。
//
// defaultTimeout <= 0 时不替换零值（保持旧的 "timeout_seconds>0 才清扫" 行为），
// 供未装配默认值的调用方回落。
func (r *PipelineRunRepository) FindTimedOut(now time.Time, defaultTimeout time.Duration) ([]models.PipelineRun, error) {
	const terminal = "('Succeeded','Failed','Error','Cancelled','Canceled')"
	q := r.DB.
		Where("phase NOT IN " + terminal)
	if defaultTimeout > 0 {
		q = q.Where("COALESCE(start_time, created_at) + make_interval(secs => COALESCE(NULLIF(timeout_seconds, 0), ?)) < ?", int(defaultTimeout/time.Second), now)
	} else {
		q = q.Where("timeout_seconds > 0").
			Where("COALESCE(start_time, created_at) + make_interval(secs => timeout_seconds) < ?", now)
	}
	var runs []models.PipelineRun
	if err := q.Find(&runs).Error; err != nil {
		return nil, err
	}
	return runs, nil
}

// FindQueued returns O-41 PendingQueue runs, oldest first, so the background
// sweep can promote them to Pending as capacity frees. limit<=0 means unbounded.
func (r *PipelineRunRepository) FindQueued(limit int) ([]models.PipelineRun, error) {
	var runs []models.PipelineRun
	q := r.DB.Where("phase = ?", string(models.PipelineRunPendingQueue)).Order("created_at asc")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Find(&runs).Error; err != nil {
		return nil, err
	}
	return runs, nil
}

// ---- Compare-and-swap phase writes -----------------------------------------
//
// pipeline_runs rows have several concurrent writers (status reflux, timeout
// reaper, queued-run promoter, cancel, redispatch). Every phase transition
// below is guarded by a WHERE clause on the current phase, so a writer holding
// a stale snapshot can never overwrite a newer state — the guard lives in the
// UPDATE itself, not in a read-then-check that two goroutines can race past.

// TransitionPhase flips a run to `phase` only while it still sits in one of
// `fromPhases`. Empty `message` and nil `completionTime` leave those columns
// untouched. Returns the number of rows updated (0 = another writer moved the
// row first).
func (r *PipelineRunRepository) TransitionPhase(id uuid.UUID, fromPhases []string, phase runnerapi.PipelineRunPhase, message string, completionTime *time.Time) (int64, error) {
	updates := map[string]any{"phase": phase}
	if message != "" {
		updates["message"] = message
	}
	if completionTime != nil {
		updates["completion_time"] = *completionTime
	}
	q := r.DB.Model(&models.PipelineRun{}).
		Where("id = ? AND phase IN ?", id, fromPhases).
		Updates(updates)
	return q.RowsAffected, q.Error
}

// ApplyStatusFrame writes one status reflux frame. The WHERE clause makes a
// terminal phase absorbing: no late non-terminal frame and no duplicate
// terminal frame can rewrite the recorded outcome. Optional columns are only
// written when the frame carries them, so a frame without timestamps never
// erases stored ones. Returns the number of rows updated (0 = the run is
// already terminal and the frame was ignored).
func (r *PipelineRunRepository) ApplyStatusFrame(id uuid.UUID, phase runnerapi.PipelineRunPhase, message string, startTime, completionTime *time.Time, terminalPhases []string) (int64, error) {
	updates := map[string]any{"phase": phase, "message": message}
	if startTime != nil {
		updates["start_time"] = *startTime
	}
	if completionTime != nil {
		updates["completion_time"] = *completionTime
	}
	q := r.DB.Model(&models.PipelineRun{}).
		Where("id = ? AND phase NOT IN ?", id, terminalPhases).
		Updates(updates)
	return q.RowsAffected, q.Error
}

// CreateRunWithQuota atomically resolves the O-41 start phase and persists the
// run together with its seeded task/approval rows. The pipeline row lock
// serializes concurrent triggers of the same pipeline, so the count and the
// insert observe one another — two simultaneous triggers cannot both pass the
// quota check (forbid rejects with ErrConcurrencyForbid; queue yields a
// PendingQueue phase). A seed failure rolls the whole trigger back: no run row
// can outlive its missing task rows.
//
// This is the authoritative O-41 gate. The service-level guardConcurrency
// pre-check runs an unlocked count outside this transaction and can be raced;
// whatever it decided, the decision below is the one that holds.
func (r *PipelineRunRepository) CreateRunWithQuota(run *models.PipelineRun, pipelineID uuid.UUID, policy string, limit int64, activePhases []string, taskRuns []models.TaskRun, approvals []models.PipelineApproval) error {
	return r.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT id FROM pipelines WHERE id = ? FOR UPDATE", pipelineID).Error; err != nil {
			return err
		}
		n, err := countActiveByPipeline(tx, pipelineID, activePhases)
		if err != nil {
			return err
		}
		switch {
		case policy == pipelinemodels.ConcurrencyForbid && n >= 1:
			return models.ErrConcurrencyForbid
		case policy == pipelinemodels.ConcurrencyQueue && n >= limit:
			run.Phase = models.PipelineRunPendingQueue
		default:
			run.Phase = runnerapi.PipelineRunPending
		}
		if err := tx.Create(run).Error; err != nil {
			return err
		}
		for i := range taskRuns {
			taskRuns[i].PipelineRunID = run.ID
			if err := tx.Create(&taskRuns[i]).Error; err != nil {
				return err
			}
		}
		for i := range approvals {
			approvals[i].RunID = run.ID
			approvals[i].PipelineID = run.PipelineID
			if err := tx.Create(&approvals[i]).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
