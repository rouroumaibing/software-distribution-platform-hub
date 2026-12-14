package service

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/cronexpr"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// RunStarter is the slice of PipelineRunService the trigger service needs.
// An interface (not the concrete type) keeps pipeline → run a one-way,
// wiring-time dependency — run already depends on pipeline, so the reverse
// hard reference would be an import cycle (same pattern as run's VarSource).
type RunStarter interface {
	Trigger(pipelineID uuid.UUID, req *runmodels.TriggerRequest) ([]*runmodels.PipelineRun, error)
}

// TriggerStore is the persistence surface of the trigger service. The gorm
// repository implements it; tests substitute fakes.
type TriggerStore interface {
	Create(*models.PipelineTrigger) error
	GetByID(uuid.UUID) (*models.PipelineTrigger, error)
	Update(*models.PipelineTrigger) error
	Delete(uuid.UUID) error
	FindByPipeline(uuid.UUID, common.Pagination) ([]models.PipelineTrigger, int64, error)
	FindEnabledByType(string) ([]models.PipelineTrigger, error)
	ClaimDueCron(tx *gorm.DB) ([]models.PipelineTrigger, error)
	UpdateLastTriggered(tx *gorm.DB, id uuid.UUID, at time.Time) error
}

// TriggerService manages PipelineTrigger rows (ui-12 §4.3 / N-21): CRUD +
// validation, the in-built cron scheduler (ticker + FOR UPDATE SKIP LOCKED
// claim), webhook token lifecycle, and run.finished event evaluation.
type TriggerService struct {
	repo    TriggerStore
	db      *gorm.DB
	starter RunStarter
	now     func() time.Time
}

func NewTriggerService(repo TriggerStore, db *gorm.DB, starter RunStarter) *TriggerService {
	return &TriggerService{repo: repo, db: db, starter: starter, now: time.Now}
}

// ---- CRUD -----------------------------------------------------------------

func validTriggerType(t string) bool {
	return t == models.TriggerTypeCron || t == models.TriggerTypeWebhook || t == models.TriggerTypeEvent
}

// cronExprOf extracts and validates the cron expression from Spec.
func cronExprOf(spec datatypes.JSON) (*cronexpr.Expr, error) {
	var body struct {
		Expr string `json:"expr"`
	}
	if len(spec) > 0 {
		if err := json.Unmarshal(spec, &body); err != nil {
			return nil, fmt.Errorf("spec 不是合法 JSON: %w", err)
		}
	}
	if body.Expr == "" {
		return nil, fmt.Errorf("cron 触发器须声明 spec.expr")
	}
	return cronexpr.Parse(body.Expr)
}

// validate checks type-specific Spec; returns an error the handler maps to
// 400 (字段级即时校验的契约：非法 cron 在保存时就拒绝，不等到第一次触发).
func validate(t string, spec datatypes.JSON) error {
	switch t {
	case models.TriggerTypeCron:
		_, err := cronExprOf(spec)
		return err
	case models.TriggerTypeWebhook:
		return nil
	case models.TriggerTypeEvent:
		var es models.EventSpec
		if len(spec) == 0 {
			return fmt.Errorf("event 触发器须声明 spec.onPipelineId")
		}
		if err := json.Unmarshal(spec, &es); err != nil {
			return fmt.Errorf("spec 不是合法 JSON: %w", err)
		}
		if es.OnPipelineID == uuid.Nil {
			return fmt.Errorf("event 触发器须声明 spec.onPipelineId")
		}
		return nil
	}
	return fmt.Errorf("未知触发器类型 %q", t)
}

func (s *TriggerService) Create(pipelineID uuid.UUID, trig *models.PipelineTrigger, createdBy string) (*models.PipelineTrigger, error) {
	if trig.Name == "" {
		return nil, fmt.Errorf("触发器名称不能为空")
	}
	if !validTriggerType(trig.Type) {
		return nil, fmt.Errorf("触发器类型须为 cron / webhook / event")
	}
	if err := validate(trig.Type, trig.Spec); err != nil {
		return nil, err
	}
	trig.PipelineID = pipelineID
	trig.CreatedBy = createdBy
	if trig.Type == models.TriggerTypeEvent {
		spec := models.DecodeEventSpec(trig.Spec)
		if spec.OnPipelineID != uuid.Nil {
			if err := s.rejectEventCycle(uuid.Nil, pipelineID, spec.OnPipelineID); err != nil {
				return nil, err
			}
		}
	}
	if trig.Type == models.TriggerTypeWebhook {
		token, err := newWebhookToken()
		if err != nil {
			return nil, err
		}
		trig.Token = token
	}
	if err := s.repo.Create(trig); err != nil {
		return nil, err
	}
	return trig, nil
}

func (s *TriggerService) Get(id uuid.UUID) (*models.PipelineTrigger, error) {
	return s.repo.GetByID(id)
}

func (s *TriggerService) List(pipelineID uuid.UUID, p common.Pagination) ([]models.PipelineTrigger, int64, error) {
	return s.repo.FindByPipeline(pipelineID, p)
}

// Update patches editable fields (name/enabled/spec); type is immutable.
func (s *TriggerService) Update(id uuid.UUID, patch *models.PipelineTrigger) (*models.PipelineTrigger, error) {
	existing, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	if patch.Name != "" {
		existing.Name = patch.Name
	}
	if patch.Spec != nil && len(patch.Spec) > 0 {
		if err := validate(existing.Type, patch.Spec); err != nil {
			return nil, err
		}
		existing.Spec = patch.Spec
	}
	existing.Enabled = patch.Enabled
	if existing.Type == models.TriggerTypeEvent {
		spec := models.DecodeEventSpec(existing.Spec)
		if spec.OnPipelineID != uuid.Nil {
			// 评估的是更新后的边，排除本触发器自身存储中的旧边。
			if err := s.rejectEventCycle(existing.ID, existing.PipelineID, spec.OnPipelineID); err != nil {
				return nil, err
			}
		}
	}
	if err := s.repo.Update(existing); err != nil {
		return nil, err
	}
	return existing, nil
}

func (s *TriggerService) Delete(id uuid.UUID) error { return s.repo.Delete(id) }

// Rotate regenerates a webhook trigger's token; the new value is returned
// exactly once (展示一次 + 轮换 的契约).
func (s *TriggerService) Rotate(id uuid.UUID) (string, error) {
	existing, err := s.repo.GetByID(id)
	if err != nil {
		return "", err
	}
	if existing.Type != models.TriggerTypeWebhook {
		return "", fmt.Errorf("仅 webhook 触发器可轮换签名")
	}
	token, err := newWebhookToken()
	if err != nil {
		return "", err
	}
	existing.Token = token
	if err := s.repo.Update(existing); err != nil {
		return "", err
	}
	return token, nil
}

// AuthorizeWebhook constant-time checks a presented token against a trigger.
func (s *TriggerService) AuthorizeWebhook(id uuid.UUID, presented string) (*models.PipelineTrigger, bool) {
	trig, err := s.repo.GetByID(id)
	if err != nil || trig.Type != models.TriggerTypeWebhook || trig.Token == "" || presented == "" {
		return nil, false
	}
	if subtle.ConstantTimeCompare([]byte(presented), []byte(trig.Token)) != 1 {
		return nil, false
	}
	return trig, true
}

// PreviewCron parses expr and returns the next n fire times (console 的
// 未来 5 次预览 / 非法即时校验端点).
func (s *TriggerService) PreviewCron(expr string, n int) ([]time.Time, error) {
	parsed, err := cronexpr.Parse(expr)
	if err != nil {
		return nil, err
	}
	if n <= 0 || n > 10 {
		n = 5
	}
	return parsed.NextN(s.now(), n)
}

// newWebhookToken mints 128-bit of entropy, hex-encoded with a wh_ prefix.
func newWebhookToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成 webhook token 失败: %w", err)
	}
	return "wh_" + hex.EncodeToString(b), nil
}

// ---- cron scheduler ---------------------------------------------------------

// StartScheduler runs the cron tick loop until ctx is cancelled. Interval is
// the tick cadence (default 1 minute; tests pass shorter values).
func (s *TriggerService) StartScheduler(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.tick()
			}
		}
	}()
}

// tick claims enabled cron triggers and fires the due ones. Claim, fire and
// the LastTriggeredAt stamp share one transaction: the FOR UPDATE SKIP LOCKED
// row locks held by ClaimDueCron are only released at commit, so a replica's
// claimed rows cannot be claimed again by an overlapping tick, and fire +
// stamp take effect atomically. A failed fire does NOT stamp, so the next
// tick retries (missed-fire = retry, not skip).
func (s *TriggerService) tick() {
	now := s.now()
	if s.db == nil {
		// No DB handle wired (fake stores in tests): fall back to the
		// per-call path, the lock semantics are the fake's then.
		s.claimFireStamp(nil, now)
		return
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		s.claimFireStamp(tx, now)
		return nil
	}); err != nil {
		applog.Warnf("trigger: cron tick failed: %v", err)
	}
}

// claimFireStamp runs the claim → fire → stamp pass over tx (nil for the
// no-DB fallback).
func (s *TriggerService) claimFireStamp(tx *gorm.DB, now time.Time) {
	trigs, err := s.repo.ClaimDueCron(tx)
	if err != nil {
		applog.Warnf("trigger: cron claim failed: %v", err)
		return
	}
	for i := range trigs {
		trig := &trigs[i]
		expr, err := cronExprOf(trig.Spec)
		if err != nil {
			// 行内脏数据：记日志、跳过，不让一条坏数据毒死整个 tick。
			applog.Warnf("trigger %s (%s): bad cron spec, skipped: %v", trig.ID, trig.Name, err)
			continue
		}
		base := now.Add(-time.Minute)
		if trig.LastTriggeredAt != nil {
			base = *trig.LastTriggeredAt
		} else {
			base = trig.CreatedAt
		}
		next, err := expr.Next(base)
		if err != nil || next.After(now) {
			continue // not due
		}
		if err := s.fire(trig, "cron"); err != nil {
			applog.Warnf("trigger %s (%s): fire failed (will retry next tick): %v", trig.ID, trig.Name, err)
			continue
		}
		if err := s.repo.UpdateLastTriggered(tx, trig.ID, now); err != nil {
			applog.Warnf("trigger %s (%s): stamp last_triggered_at failed: %v", trig.ID, trig.Name, err)
		}
	}
}

// fire starts a run via the wired RunStarter. Source名 becomes TriggeredBy
// ("cron:<名称>" / "webhook:<名称>" / "event:<名称>").
func (s *TriggerService) fire(trig *models.PipelineTrigger, source string) error {
	if s.starter == nil {
		return fmt.Errorf("trigger: RunStarter 未装配")
	}
	req := &runmodels.TriggerRequest{
		TriggeredBy: source + ":" + trig.Name,
		// 服务主体（plans/INITIATED-BY-ME-2026-12-09.md §3）：自动触发没有人类身份，
		// triggered_by_sub 写 svc:<source>:<name> —— 不对应任何用户，「我发起的」自然
		// 查不到，符合预期；展示列沿用 source:<name> 文案。
		TriggeredBySub: "svc:" + source + ":" + trig.Name,
		TriggerSource:  source,
	}
	runs, err := s.starter.Trigger(trig.PipelineID, req)
	if err != nil {
		return err
	}
	applog.Infof("trigger: %s trigger %q fired pipeline %s → %d run(s)", source, trig.Name, trig.PipelineID, len(runs))
	return nil
}

// InvokeWebhook fires an already-token-authorized webhook trigger and stamps
// its LastTriggeredAt. Split from AuthorizeWebhook so the handler keeps the
// auth/enable checks and the service owns firing.
func (s *TriggerService) InvokeWebhook(trig *models.PipelineTrigger) error {
	if err := s.fire(trig, "webhook"); err != nil {
		return err
	}
	return s.repo.UpdateLastTriggered(s.db, trig.ID, s.now())
}

// ---- event trigger cycle guard ----------------------------------------------

// eventEdges collects the finish→fire edges of enabled event triggers:
// finishing pipeline W triggers pipeline P (edge W→P). Triggers whose id ==
// excludeID are skipped so Update evaluates the graph with its own new edge
// rather than its stale stored one.
func (s *TriggerService) eventEdges(excludeID uuid.UUID) (map[uuid.UUID][]uuid.UUID, error) {
	trigs, err := s.repo.FindEnabledByType(models.TriggerTypeEvent)
	if err != nil {
		return nil, err
	}
	edges := make(map[uuid.UUID][]uuid.UUID, len(trigs))
	for i := range trigs {
		if trigs[i].ID == excludeID {
			continue
		}
		spec := models.DecodeEventSpec(trigs[i].Spec)
		if spec.OnPipelineID == uuid.Nil {
			continue
		}
		edges[spec.OnPipelineID] = append(edges[spec.OnPipelineID], trigs[i].PipelineID)
	}
	return edges, nil
}

// rejectEventCycle reports whether a trigger on pipeline `on` watching
// pipeline `watched` closes a cycle in the enabled event-trigger graph: the
// finish of `on` would eventually re-fire `on`, producing an unbounded
// mutual-triggering run storm.
func (s *TriggerService) rejectEventCycle(excludeID, on, watched uuid.UUID) error {
	if on == watched {
		return fmt.Errorf("event 触发器不能监听自身 pipeline（完成即自触发，无限循环）")
	}
	edges, err := s.eventEdges(excludeID)
	if err != nil {
		return err
	}
	visited := make(map[uuid.UUID]bool)
	stack := append([]uuid.UUID(nil), edges[watched]...)
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == on {
			return fmt.Errorf("event 触发器会形成触发环（pipeline %s 的完成最终会再次触发自身），拒绝保存", on)
		}
		if visited[cur] {
			continue
		}
		visited[cur] = true
		stack = append(stack, edges[cur]...)
	}
	return nil
}

// ---- run.finished event -----------------------------------------------------

// EvaluateRunFinished fires every enabled event trigger watching pipelineID
// whose status filter matches the just-finished phase. Best-effort: failures
// log and do not propagate (状态回写路径不容触发器故障毒化).
func (s *TriggerService) EvaluateRunFinished(finishedPipelineID uuid.UUID, phase string) {
	trigs, err := s.repo.FindEnabledByType(models.TriggerTypeEvent)
	if err != nil {
		applog.Warnf("trigger: event scan failed: %v", err)
		return
	}
	for i := range trigs {
		trig := &trigs[i]
		spec := models.DecodeEventSpec(trig.Spec)
		if spec.OnPipelineID != finishedPipelineID {
			continue
		}
		matched := false
		for _, st := range spec.Statuses {
			if st == phase {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if err := s.fire(trig, "event"); err != nil {
			applog.Warnf("trigger %s (%s): event fire failed: %v", trig.ID, trig.Name, err)
			continue
		}
		if err := s.repo.UpdateLastTriggered(s.db, trig.ID, s.now()); err != nil {
			applog.Warnf("trigger %s (%s): stamp last_triggered_at failed: %v", trig.ID, trig.Name, err)
		}
	}
}
