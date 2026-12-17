package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// ErrNoOnlineTarget is returned by Trigger when no Runner is connected and
// reachable to accept the dispatched work.
var ErrNoOnlineTarget = errors.New("no online target available to run this pipeline")

// Dispatcher is the narrow interface the run service needs to signal work to
// a Runner (§2.6 target state). The gateway implements it; declaring it here
// keeps the service decoupled from the gateway package. Since the notify/claim
// switch it carries NO payload: job specs are pulled by the Runner over HTTP
// from the shared dispatch_jobs table, and this interface only emits the
// best-effort "work is waiting" signal.
type Dispatcher interface {
	// NotifyJobs pings the Runner owning the target that dispatch jobs are
	// waiting. Best-effort by design: ErrNoRunner / a lost frame costs only
	// latency (the Runner's claim poller recovers), never correctness.
	NotifyJobs(ctx context.Context, targetID uuid.UUID) error
	// HasLocalConn reports whether the dispatcher holds a live connection for
	// the target on THIS instance. The gateway's connection registry is
	// per-pod state; the pending-delivery pump consults it so only the
	// connection-owning replica emits the notify signal, and replicas
	// without the connection skip without any database writes. Gates latency
	// only — delivery correctness rides the HTTP claim path (§2.6).
	HasLocalConn(targetID uuid.UUID) bool
}

// DispatchJobStore is the narrow persistence surface the run service needs for
// the durable dispatch queue. Declared as an interface (rather than depending
// on the concrete *repository.DispatchJobRepository) so callers and tests can
// substitute a fake without a live Postgres.
type DispatchJobStore interface {
	Create(*models.DispatchJob) error
	GetByID(id uuid.UUID) (*models.DispatchJob, error)
	ListPendingByTarget(targetID uuid.UUID) ([]models.DispatchJob, error)
	MarkDispatching(id uuid.UUID) (int64, error)
	MarkDispatched(id uuid.UUID) error
	// MarkPending releases a claimed job back to pending without consuming
	// the retry budget — used when delivery failed only because the target
	// was offline (ErrNoRunner); the reconnect drain redelivers it.
	MarkPending(id uuid.UUID) error
	MarkFailed(id uuid.UUID, lastErr string, nextRetryAt time.Time) error
	MarkDead(id uuid.UUID, lastErr string) error
	ListDueRetry(now time.Time) ([]models.DispatchJob, error)
	// ListStaleDispatching / ListStaleDispatched feed the lost-delivery reaper:
	// post-CAS states whose outcome is unknown (hub restart between CAS win and
	// the terminal mark, claim response lost in transit, WS write into a dead
	// peer). Nothing else re-examines these states; see sweepOnce.
	ListStaleDispatching(cutoff time.Time) ([]models.DispatchJob, error)
	ListStaleDispatched(cutoff time.Time) ([]models.DispatchJob, error)
	// ListPending returns offline-released jobs waiting for a delivery route,
	// oldest-first, capped at limit. Feeds the pending-delivery pump.
	ListPending(limit int) ([]models.DispatchJob, error)
	// LatestByRun returns the most recently created dispatch job for a run,
	// used by Redispatch to copy the last payload for a retry.
	LatestByRun(pipelineRunID uuid.UUID) (*models.DispatchJob, error)
	// MarkCompleted retires a finished execution segment while keeping its
	// pod ref for cleanup.
	MarkCompleted(id uuid.UUID) error
	// ListActiveApplyByRun is the one-segment-per-run guard used by the
	// orchestrator before enqueuing a resume segment.
	ListActiveApplyByRun(pipelineRunID uuid.UUID) ([]models.DispatchJob, error)
	// ReleaseHeld flips a held (O-41 queued) job back to pending so the
	// sweeper/drain delivers it once the run is promoted. Returns rows affected.
	ReleaseHeld(pipelineRunID uuid.UUID) (int64, error)
}

// PipelineRunStore is the persistence surface over pipeline_runs. Declared as
// an interface so tests can substitute an in-memory fake without Postgres.
type PipelineRunStore interface {
	Create(*models.PipelineRun) error
	GetByID(id uuid.UUID) (*models.PipelineRun, error)
	Update(*models.PipelineRun) error
	GetByCRNameTarget(crName string, targetID uuid.UUID) (*models.PipelineRun, error)
	FindByPipelineID(pipelineID uuid.UUID, p common.Pagination) ([]models.PipelineRun, int64, error)
	// FindAll 的 phase / componentID / createdAfter / triggeredBy 都是可选过滤（零值 = 不过滤）。
	// createdAfter 支持 N-1 运行时间窗过滤（STATUS §2 #15）。
	// triggeredBy 支持运行中心触发人筛选（console P2，2026-10-08）。
	// assignee="me"（subject=token sub）按审批中心同一身份谓词筛"待我审批"（N-2 收口，
	// plans/ASSIGNEE-ME-PENDING-APPROVAL-2026-12-09.md §4.1）。
	FindAll(p common.Pagination, phase string, componentID uuid.UUID, orgIDs []uuid.UUID, createdAfter *time.Time, triggeredBy, assignee, subject string) ([]models.PipelineRun, int64, error)
	// FindTimedOut returns non-terminal runs whose timeout has elapsed as of
	// now (O-39): timeout_seconds>0 AND COALESCE(start_time, created_at) +
	// timeout_seconds has passed. Used by SweepRunTimeouts.
	FindTimedOut(now time.Time) ([]models.PipelineRun, error)
	// CountActiveByPipeline counts runs of a pipeline in any of the given
	// phases (empty phases → 0). Used by the O-41 concurrency guard.
	CountActiveByPipeline(pipelineID uuid.UUID, phases []string) (int64, error)
	// FindQueued returns PendingQueue runs (O-41), oldest first, for the
	// background promoter to wake up as capacity frees.
	FindQueued(limit int) ([]models.PipelineRun, error)
}

// TaskRunStore is the persistence surface over task_runs.
type TaskRunStore interface {
	Upsert(*models.TaskRun) error
	SaveStatus(runID uuid.UUID, ts runnerapi.TaskRunStatusSummary) error
	GetByRunAndTaskName(runID uuid.UUID, taskName string) (*models.TaskRun, error)
	ListByPipelineRunID(runID uuid.UUID) ([]models.TaskRun, error)
}

// GenerationStore is the rerun-generation surface over task_runs. Kept
// separate from TaskRunStore so existing single-purpose fakes are unaffected;
// nil (tests / unwired) = generation features degrade gracefully: the gate
// simply sees no awaiting tasks and history is empty, while phase CAS and
// token mint (the core rerun fixes) still work. Production wiring injects the
// same TaskRunRepository instance that backs taskRepo.
type GenerationStore interface {
	MarkAwaitingGeneration(runID uuid.UUID, taskName, operator string) error
	AwaitingGenerations(runID uuid.UUID) (map[string]string, error)
	ListAttempts(taskRunID uuid.UUID) ([]models.TaskRunAttempt, error)
}

// PipelineDefStore reads the pipeline definition (version + component).
type PipelineDefStore interface {
	GetByID(id uuid.UUID) (*pipelinemodels.Pipeline, error)
}

// StageStore lists a pipeline's stages in sequence order.
type StageStore interface {
	ListByPipelineID(pipelineID uuid.UUID) ([]pipelinemodels.PipelineStage, error)
}

// TaskTemplateStore lists a stage's task templates.
type TaskTemplateStore interface {
	ListByStageID(stageID uuid.UUID) ([]pipelinemodels.PipelineTaskTemplate, error)
	// ListAll backs the P1 global key-scope bridge (runner-auth.md §4).
	ListAll() ([]pipelinemodels.PipelineTaskTemplate, error)
}

// TargetStore resolves targets by id / lists online ones.
type TargetStore interface {
	Get(id uuid.UUID) (*targetmodels.Target, error)
	List(p common.Pagination) ([]targetmodels.Target, int64, error)
}

// LogStore persists streamed log chunks for later retrieval by the G2
// log-read endpoint. Declared as an interface so tests can substitute a fake
// without a live Postgres.
type LogStore interface {
	Append(*models.TaskRunLog) error
	ListByRunTask(runID uuid.UUID, taskName string, p common.Pagination) ([]models.TaskRunLog, int64, error)
	// ListRunTail feeds the run-level SSE cursor (ui-12 §5.5)：run 全任务的
	// created_at 游标增量。Tests 用不上的 fake 只需返回空。
	ListRunTail(runID uuid.UUID, since time.Time, limit int) ([]models.TaskRunLog, error)
}

// PipelineApprovalStore is the persistence surface over pipeline_approvals
// (DATA-MODEL §7.4). The hub records the audit trail + self-review gate here;
// the runner still owns the DAG pause.
type PipelineApprovalStore interface {
	Create(*models.PipelineApproval) error
	GetByRunAndTask(runID, taskRunID uuid.UUID) (*models.PipelineApproval, error)
	Update(*models.PipelineApproval) error
	ListByRun(runID uuid.UUID) ([]models.PipelineApproval, error)
	// ListPending feeds the approval-timeout sweeper (B-11 审批超时).
	ListPending(limit int) ([]models.PipelineApproval, error)
	// ListCenter serves the approval center's three views (ui-12 §5.1).
	ListCenter(view, subject string, limit int) ([]models.PipelineApproval, error)
}

// terminalRunPhases is the absorbing set for status reflux: once a run sits in
// one of these phases no further frame may rewrite its row. "Error" and the
// legacy "Canceled" spelling are included so rows written by older builds are
// protected too.
var terminalRunPhases = []string{
	string(runnerapi.PipelineRunSucceeded),
	string(runnerapi.PipelineRunFailed),
	string(runnerapi.PipelineRunCancelled),
	"Error",
	"Canceled",
}

// statusFrameStore is the optional capability that writes status reflux
// through a phase-guarded UPDATE (terminal phases absorbing). Stores without
// it fall back to the snapshot-then-save write.
type statusFrameStore interface {
	ApplyStatusFrame(id uuid.UUID, phase runnerapi.PipelineRunPhase, message string, startTime, completionTime *time.Time, terminalPhases []string) (int64, error)
}

// phaseCASStore is the optional capability for compare-and-swap phase
// transitions (reaper, promoter, cancel, redispatch). Stores without it fall
// back to the snapshot-then-save write.
type phaseCASStore interface {
	TransitionPhase(id uuid.UUID, fromPhases []string, phase runnerapi.PipelineRunPhase, message string, completionTime *time.Time) (int64, error)
}

// quotaTxStore is the optional capability for the transactional trigger path:
// the O-41 quota decision, the run row and its seeded task/approval rows
// commit atomically under the pipeline row lock. Stores without it fall back
// to the sequential resolve-then-insert path.
type quotaTxStore interface {
	CreateRunWithQuota(run *models.PipelineRun, pipelineID uuid.UUID, policy string, limit int64, activePhases []string, taskRuns []models.TaskRun, approvals []models.PipelineApproval) error
}

// approvalClaimStore is the optional capability that stamps approval
// decisions through a status='Pending' CAS. Stores without it fall back to
// the snapshot-then-save write.
type approvalClaimStore interface {
	ClaimDecision(id uuid.UUID, status, approver, comment string, decidedAt time.Time) (int64, error)
	// ReleaseAutoClaim returns a timeout-sweep claim back to Pending when the
	// reject command could not be enqueued after the claim won. The guard
	// columns make the release a no-op once a human decision owns the row.
	ReleaseAutoClaim(id uuid.UUID, autoApprover string) error
}

// ComponentMetaStore resolves a pipeline's owning component + org, used to
// denormalize org_id / component_id onto hub-side PipelineApproval rows.
type ComponentMetaStore interface {
	ResolveComponentOrg(pipelineID uuid.UUID) (componentID, orgID uuid.UUID, err error)
}

// EnvironmentMetaStore resolves the environment a run binds to, from the
// trigger-time (component, target, namespace) triple. ok=false = absent or
// ambiguous — the run row stays environment-less (fail-open; ui-12 §5.1
// 环境覆盖档的执行前提：run 行反规范化 environment_id).
type EnvironmentMetaStore interface {
	UniqueByComponentTargetNamespace(componentID, targetID uuid.UUID, namespace string) (envID uuid.UUID, ok bool)
}

// PipelineRunOptions aggregates every optional collaborator and business
// policy of PipelineRunService. A dependency is only ever present when its
// matching *Enabled switch is true; a switch without its dependency is a
// construction error. This replaces the setter pattern where nil variously
// meant "disabled", "legacy fallback", "any approver" or "drop event".
type PipelineRunOptions struct {
	RolloutRefluxEnabled          bool
	RolloutStore                  RolloutSnapshotStore
	EnvironmentAttributionEnabled bool
	EnvironmentMetaStore          EnvironmentMetaStore
	ProductionApprovalEnabled     bool
	ProductionPolicy              ProductionPolicy
	ArtifactRegistrationEnabled   bool
	ArtifactRegistry              ArtifactRegistry
	VariableTierResolutionEnabled bool
	VarSource                     VarSource
	ApprovalPolicyEnabled         bool
	ApprovalPolicyStore           ApprovalPolicyStore
	ComponentGovernanceEnabled    bool
	ComponentGuard                ComponentGuard
	ChangeWindowGuardEnabled      bool
	ChangeWindowGuard             func() error
	RunFinishedHookEnabled        bool
	RunFinishedHook               func(pipelineID uuid.UUID, phase string)
	NotifyEnabled                 bool
	NotifySink                    func(evt, subject, title, body string)
	// JobServiceAccount is injected verbatim; empty keeps the legacy default SA.
	JobServiceAccount string
	// RunConcurrencyLimit <= 0 falls back to DefaultRunConcurrencyLimit.
	RunConcurrencyLimit int
	// SweepInterval <= 0 uses the 15s default.
	SweepInterval time.Duration
	// PendingDeliveryInterval is the cadence of the per-instance pending
	// dispatch delivery pump: pending (offline-released) jobs whose target
	// connection is held by THIS instance are delivered promptly instead of
	// waiting for the Runner's claim poll. Needed because the gateway
	// connection registry is per-pod state and the hub runs multi-replica:
	// a trigger landing on a replica without the connection releases the job
	// to pending, and only the connection-owning replica can push it.
	// <= 0 uses the 1s default.
	PendingDeliveryInterval time.Duration
	// DeliveryLostTimeout bounds how long a job may sit in a post-CAS state
	// (dispatching/dispatched) before the sweeper reclaims it as lost. 0 uses
	// the 5m default. Runner-side apply is idempotent, so reaping and
	// redelivering a round whose outcome was never confirmed is safe.
	DeliveryLostTimeout time.Duration
}

// Summary renders the effective policy for the startup log.
func (o PipelineRunOptions) Summary() string {
	return fmt.Sprintf(
		"productionApproval=%t approvalPolicy=%t changeWindow=%t componentGovernance=%t "+
			"variableTiers=%t artifactRegistration=%t rolloutReflux=%t envAttribution=%t "+
			"finishedHook=%t notify=%t jobSA=%t concurrency=%d sweep=%s",
		o.ProductionApprovalEnabled, o.ApprovalPolicyEnabled, o.ChangeWindowGuardEnabled,
		o.ComponentGovernanceEnabled, o.VariableTierResolutionEnabled, o.ArtifactRegistrationEnabled,
		o.RolloutRefluxEnabled, o.EnvironmentAttributionEnabled, o.RunFinishedHookEnabled,
		o.NotifyEnabled, o.JobServiceAccount != "", o.RunConcurrencyLimit, o.SweepInterval)
}

// PipelineRunService intentionally does NOT satisfy common.CRUDService —
// a run isn't created from arbitrary user JSON (it's assembled server-side
// from a Pipeline's current stages/tasks + target), and Delete
// isn't a normal operation on history. Handler wires these methods by hand.
type PipelineRunService struct {
	repo     PipelineRunStore
	taskRepo TaskRunStore
	// generationStore is the rerun-generation persistence surface (rerun #30).
	// Optional: nil in legacy test fixtures = generation gate/history disabled,
	// core phase-CAS + token-mint rerun fixes still apply.
	generationStore  GenerationStore
	pipelineRepo     PipelineDefStore
	varSource        VarSource
	stageRepo        StageStore
	taskTemplateRepo TaskTemplateStore
	targetSvc        TargetStore
	dispatcher       Dispatcher
	dispatchRepo     DispatchJobStore
	logRepo          LogStore
	approvalRepo     PipelineApprovalStore
	componentMeta    ComponentMetaStore
	environmentMeta  EnvironmentMetaStore

	runConcurrencyLimit int
	productionPolicy    ProductionPolicy
	finishedHook        func(pipelineID uuid.UUID, phase string)
	notifySink          func(evt, subject, title, body string)
	changeWindowGuard   func() error
	componentGuard      ComponentGuard
	approvalPolicyStore ApprovalPolicyStore
	artifactRegistry    ArtifactRegistry
	jobServiceAccount   string
	sweepInterval       time.Duration
	pendingDeliverIntvl time.Duration
	deliveryLostTimeout time.Duration
	rolloutStore        RolloutSnapshotStore
	// approveTx 为 nil 时（单测/未装配形态）Approve 保持旧的两段顺序写；
	// 生产装配注入 GormApproveTxCoordinator 后，双写同事务（#4 收口）。
	approveTx ApproveTxCoordinator

	// runTokenMinter 铸造 per-run 短时效 token（runner-auth.md §3），随
	// dispatch 帧下发。nil = 未装配（单测），触发降级 legacy 声明集路径。
	runTokenMinter *runtoken.Minter

	// sweepGate 为 nil 时后台扫描无条件执行（单实例 / 双集群开关关闭）。
	// 启用协调框架时由装配方注入 Role()==master 判断：扫描是唯一执行者
	// 后台工作，standby 静默跳过，接管后自动恢复。
	sweepGate func() bool

	// execEnabled flips apply dispatch to the in-hub executor track
	// (RUNNER-INHUB-EXECUTOR-2026-12-17 §3.4): enqueueDispatch stamps
	// exec_kind on new apply jobs so the executor CAS loop claims them.
	// False (default) keeps the legacy WS agent row shape. The wiring only
	// sets this when the executor actually runs (cluster + image present),
	// so a half-configured deployment never strands rows in pending.
	execEnabled bool

	// policySummary is the effective policy captured at construction time.
	policySummary string

	// advanceMu serializes orchestrator advances on one hub instance. The
	// active-segment guard in dispatch_jobs is the cross-instance lock; this
	// mutex only collapses duplicate frames arriving in the same process.
	advanceMu sync.Mutex

	// rolloutRuntimeState tracks hub-owned canary pollers (S3). Nil driver
	// = legacy / non-exec mode with no progressive delivery.
	rolloutRuntimeState
}

// RolloutSnapshotStore upserts a runner-reported RolloutStatusSummary onto
// the task's rollout_runs row (last-write-wins + step_history append).
type RolloutSnapshotStore interface {
	UpsertSnapshot(taskRunID uuid.UUID, ts runnerapi.RolloutStatusSummary, at time.Time) error
}

// PolicySummary returns the effective policy recorded at construction.
func (s *PipelineRunService) PolicySummary() string { return s.policySummary }

// SetRolloutStore is kept for existing test fixtures. Production wiring uses
// PipelineRunOptions.RolloutRefluxEnabled with an explicit dependency.
func (s *PipelineRunService) SetRolloutStore(st RolloutSnapshotStore) { s.rolloutStore = st }

// SetRunTokenMinter wires the per-run token minter (runner-auth.md §3).
// Production wiring calls this from wire.go; nil (tests) = tokens skipped,
// signing falls back to the legacy declared-set path.
func (s *PipelineRunService) SetRunTokenMinter(m *runtoken.Minter) { s.runTokenMinter = m }

// SetGenerationStore wires the rerun-generation persistence surface (#30).
// Nil (tests / unwired) keeps the legacy fakes working with generation
// features disabled while phase CAS and token mint still apply.
func (s *PipelineRunService) SetGenerationStore(st GenerationStore) { s.generationStore = st }

// SetEnvironmentMetaStore is kept for existing test fixtures. Production
// wiring uses PipelineRunOptions.EnvironmentAttributionEnabled.
func (s *PipelineRunService) SetEnvironmentMetaStore(st EnvironmentMetaStore) { s.environmentMeta = st }

// ApproveTxCoordinator runs the approve dual-write (dispatch job enqueue +
// approval record terminal state) inside ONE database transaction (#4 收口)。
// 旧路径两写独立：审批记录写失败仅 Warn，决策已入队而记录停留 Pending ——
// "Approved-but-ungranted" 的可重试窗口。事务化后任一写失败整体回滚，
// 决策未被接受，客户端重试即从头走。真实装配 = *gorm.DB.Transaction 重建
// 两个 tx 作用域 repo；单测用同步执行 fn 的 fake 覆盖顺序语义。
type ApproveTxCoordinator interface {
	WithinApprovalTx(fn func(jobs DispatchJobStore, approvals PipelineApprovalStore) error) error
}

// SetApproveTxCoordinator wires the coordinator. nil (default) keeps the
// legacy sequential writes.
func (s *PipelineRunService) SetApproveTxCoordinator(c ApproveTxCoordinator) { s.approveTx = c }

// NewPipelineRunServiceWithOptions builds a service from one explicit policy
// bundle. Each enabled switch must carry its dependency; disabled switches
// leave the field nil, preserving the established no-op behavior.
func NewPipelineRunServiceWithOptions(
	repo PipelineRunStore,
	taskRepo TaskRunStore,
	pipelineRepo PipelineDefStore,
	stageRepo StageStore,
	taskTemplateRepo TaskTemplateStore,
	targetSvc TargetStore,
	dispatcher Dispatcher,
	dispatchRepo DispatchJobStore,
	logRepo LogStore,
	approvalRepo PipelineApprovalStore,
	componentMeta ComponentMetaStore,
	opts PipelineRunOptions,
) (*PipelineRunService, error) {
	missing := func(name string) error {
		return fmt.Errorf("pipeline run option %s enabled but dependency is nil", name)
	}
	if opts.RolloutRefluxEnabled && opts.RolloutStore == nil {
		return nil, missing("RolloutRefluxEnabled")
	}
	if opts.EnvironmentAttributionEnabled && opts.EnvironmentMetaStore == nil {
		return nil, missing("EnvironmentAttributionEnabled")
	}
	if opts.ProductionApprovalEnabled && opts.ProductionPolicy == nil {
		return nil, missing("ProductionApprovalEnabled")
	}
	if opts.ArtifactRegistrationEnabled && opts.ArtifactRegistry == nil {
		return nil, missing("ArtifactRegistrationEnabled")
	}
	if opts.VariableTierResolutionEnabled && opts.VarSource == nil {
		return nil, missing("VariableTierResolutionEnabled")
	}
	if opts.ApprovalPolicyEnabled && opts.ApprovalPolicyStore == nil {
		return nil, missing("ApprovalPolicyEnabled")
	}
	if opts.ComponentGovernanceEnabled && opts.ComponentGuard == nil {
		return nil, missing("ComponentGovernanceEnabled")
	}
	if opts.ChangeWindowGuardEnabled && opts.ChangeWindowGuard == nil {
		return nil, missing("ChangeWindowGuardEnabled")
	}
	if opts.RunFinishedHookEnabled && opts.RunFinishedHook == nil {
		return nil, missing("RunFinishedHookEnabled")
	}
	if opts.NotifyEnabled && opts.NotifySink == nil {
		return nil, missing("NotifyEnabled")
	}
	sweepInterval := opts.SweepInterval
	if sweepInterval <= 0 {
		sweepInterval = 15 * time.Second
	}
	pendingDeliverIntvl := opts.PendingDeliveryInterval
	if pendingDeliverIntvl <= 0 {
		pendingDeliverIntvl = time.Second
	}
	deliveryLostTimeout := opts.DeliveryLostTimeout
	if deliveryLostTimeout <= 0 {
		deliveryLostTimeout = 5 * time.Minute
	}
	s := &PipelineRunService{
		repo:                repo,
		taskRepo:            taskRepo,
		pipelineRepo:        pipelineRepo,
		stageRepo:           stageRepo,
		taskTemplateRepo:    taskTemplateRepo,
		targetSvc:           targetSvc,
		dispatcher:          dispatcher,
		dispatchRepo:        dispatchRepo,
		logRepo:             logRepo,
		approvalRepo:        approvalRepo,
		componentMeta:       componentMeta,
		sweepInterval:       sweepInterval,
		pendingDeliverIntvl: pendingDeliverIntvl,
		deliveryLostTimeout: deliveryLostTimeout,
		jobServiceAccount:   opts.JobServiceAccount,
		runConcurrencyLimit: opts.RunConcurrencyLimit,
		policySummary:       opts.Summary(),
		rolloutRuntimeState: rolloutRuntimeState{
			rolloutStarted: map[uuid.UUID]uuid.UUID{},
		},
	}
	if opts.RolloutRefluxEnabled {
		s.rolloutStore = opts.RolloutStore
	}
	if opts.EnvironmentAttributionEnabled {
		s.environmentMeta = opts.EnvironmentMetaStore
	}
	if opts.ProductionApprovalEnabled {
		s.productionPolicy = opts.ProductionPolicy
	}
	if opts.ArtifactRegistrationEnabled {
		s.artifactRegistry = opts.ArtifactRegistry
	}
	if opts.VariableTierResolutionEnabled {
		s.varSource = opts.VarSource
	}
	if opts.ApprovalPolicyEnabled {
		s.approvalPolicyStore = opts.ApprovalPolicyStore
	}
	if opts.ComponentGovernanceEnabled {
		s.componentGuard = opts.ComponentGuard
	}
	if opts.ChangeWindowGuardEnabled {
		s.changeWindowGuard = opts.ChangeWindowGuard
	}
	if opts.RunFinishedHookEnabled {
		s.finishedHook = opts.RunFinishedHook
	}
	if opts.NotifyEnabled {
		s.notifySink = opts.NotifySink
	}
	return s, nil
}

// NewPipelineRunService keeps the original constructor for test fixtures.
// All optional policies are off; production wiring uses
// NewPipelineRunServiceWithOptions.
func NewPipelineRunService(
	repo PipelineRunStore,
	taskRepo TaskRunStore,
	pipelineRepo PipelineDefStore,
	stageRepo StageStore,
	taskTemplateRepo TaskTemplateStore,
	targetSvc TargetStore,
	dispatcher Dispatcher,
	dispatchRepo DispatchJobStore,
	logRepo LogStore,
	approvalRepo PipelineApprovalStore,
	componentMeta ComponentMetaStore,
) *PipelineRunService {
	s, err := NewPipelineRunServiceWithOptions(repo, taskRepo, pipelineRepo, stageRepo,
		taskTemplateRepo, targetSvc, dispatcher, dispatchRepo, logRepo, approvalRepo,
		componentMeta, PipelineRunOptions{})
	if err != nil {
		panic(err) // unreachable: zero options enables nothing
	}
	return s
}

// Trigger assembles a PipelineRunSpec from the pipeline's current stages/tasks
// and dispatches it. If req.TargetIDs is set, the same trigger fans out to
// every listed environment (one independent PipelineRun per target); otherwise
// a single run is created on the auto/selected target.
func (s *PipelineRunService) Trigger(pipelineID uuid.UUID, req *models.TriggerRequest) ([]*models.PipelineRun, error) {
	// §5.1 变更窗口（平台级特性开关）：开启后仅允许窗口内触发。所有来源
	// （manual/cron/webhook/event）同口径 —— 窗口挡的是"变更时机"，不分渠道。
	if s.changeWindowGuard != nil {
		if err := s.changeWindowGuard(); err != nil {
			return nil, err
		}
	}
	if len(req.TargetIDs) > 0 {
		return s.triggerFanout(pipelineID, req)
	}

	targetID, err := s.selectTarget(req.TargetID)
	if err != nil {
		return nil, err
	}
	spec, err := s.buildSpec(pipelineID, req)
	if err != nil {
		return nil, err
	}
	if err := s.enforceProductionApproval(spec, productionGuardTargets(targetID, nil)); err != nil {
		return nil, err
	}
	p, err := s.pipelineRepo.GetByID(pipelineID)
	if err != nil {
		return nil, err
	}
	ns := req.TargetNamespace
	if ns == "" {
		ns = "sdp-run"
	}
	paramsJSON, err := json.Marshal(s.triggerParams(p, req.Params))
	if err != nil {
		return nil, err
	}
	run, err := s.createRun(pipelineID, targetID, spec, ns, paramsJSON, p.Version, req)
	if err != nil {
		return nil, err
	}
	return []*models.PipelineRun{run}, nil
}

// triggerFanout creates one independent PipelineRun per target environment.
// Each environment keeps the 1:1 run↔target invariant, so all existing status
// / TaskRun logic works unchanged. Targets only need to EXIST (not be
// online): the durable dispatch queue delivers each run once its Runner
// reconnects, so a momentarily-offline environment never fails the trigger.
func (s *PipelineRunService) triggerFanout(pipelineID uuid.UUID, req *models.TriggerRequest) ([]*models.PipelineRun, error) {
	for _, tid := range req.TargetIDs {
		if _, err := s.targetSvc.Get(tid); err != nil {
			return nil, fmt.Errorf("target %s not found: %w", tid, err)
		}
	}

	spec, err := s.buildSpec(pipelineID, req)
	if err != nil {
		return nil, err
	}
	// 生产强审批（B-11）：**先**判定再建任何 run —— 拒绝时不能留下半个 fan-out。
	if err := s.enforceProductionApproval(spec, productionGuardTargets(uuid.Nil, req.TargetIDs)); err != nil {
		return nil, err
	}
	p, err := s.pipelineRepo.GetByID(pipelineID)
	if err != nil {
		return nil, err
	}
	ns := req.TargetNamespace
	if ns == "" {
		ns = "sdp-run"
	}
	paramsJSON, err := json.Marshal(s.triggerParams(p, req.Params))
	if err != nil {
		return nil, err
	}

	runs := make([]*models.PipelineRun, 0, len(req.TargetIDs))
	for _, tid := range req.TargetIDs {
		run, err := s.createRun(pipelineID, tid, spec, ns, paramsJSON, p.Version, req)
		if err != nil {
			// Partial-fanout compensation: every run created before the
			// failure is cancelled through the normal cancel path — queued /
			// pending runs retire locally with their dispatch job, runs whose
			// job already reached a runner receive the cancel command. No
			// half-batch fan-out is left behind.
			for _, done := range runs {
				if cerr := s.CancelRun(context.Background(), done.ID, "system:fanout-abort"); cerr != nil {
					applog.Warnf("run: fanout abort cancel failed for run %s: %v", done.ID, cerr)
				}
			}
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// firstNonEmpty returns the first non-empty argument ("" when all are empty).
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// createRun persists one PipelineRun + its seeded TaskRun rows, then enqueues a
// durable dispatch job. A failed delivery (Runner offline) does NOT fail the
// run — it stays Pending and the job is redelivered later by DrainTarget /
// SweepPending. Only a failure to persist the run/job itself is fatal.
func (s *PipelineRunService) createRun(pipelineID, targetID uuid.UUID, spec *runnerapi.PipelineRunSpec, ns string, paramsJSON []byte, version int, req *models.TriggerRequest) (*models.PipelineRun, error) {
	policy, err := s.concurrencyPolicyOf(pipelineID)
	if err != nil {
		return nil, err
	}
	run := &models.PipelineRun{
		PipelineID:      pipelineID,
		TargetID:        targetID,
		CRName:          fmt.Sprintf("pr-%s", uuid.New().String()[:8]),
		CRNamespace:     ns,
		CommitSHA:       req.CommitSHA,
		Params:          datatypes.JSON(paramsJSON),
		PipelineVersion: version,
		TimeoutSeconds:  spec.TimeoutSeconds,
		// 展示列：服务端注入的 preferred_username 优先，脚本/curl 直传值兜底；
		// 身份列只认认证层/触发服务写入的 TriggeredBySub（json:"-"，客户端不可声明）。
		TriggeredBy:    firstNonEmpty(req.TriggeredByName, req.TriggeredBy),
		TriggeredBySub: req.TriggeredBySub,
		TriggerSource:  triggerSourceOf(req),
	}
	componentID, orgID, haveMeta := s.denormalizeOwnership(pipelineID, targetID, ns, run)

	// Seed rows are built up-front and created atomically with the run row: a
	// seed failure rolls the whole trigger back instead of stranding a live
	// run whose task rows never landed. Task IDs are generated client-side so
	// approval rows can reference them before anything is inserted.
	taskRuns := make([]models.TaskRun, 0, len(spec.Tasks))
	for _, t := range spec.Tasks {
		taskRuns = append(taskRuns, models.TaskRun{
			ID:        uuid.New(),
			TaskName:  t.Name,
			StageName: t.Stage,
			Type:      t.Type,
			Phase:     runnerapi.TaskRunPending,
		})
	}
	approvalRows := s.buildApprovalRows(run, spec, componentID, orgID, haveMeta, taskRuns)

	if txStore, ok := s.repo.(quotaTxStore); ok {
		if err := txStore.CreateRunWithQuota(run, pipelineID, policy, int64(s.concurrencyLimit()), activeRunPhases, taskRuns, approvalRows); err != nil {
			if errors.Is(err, models.ErrConcurrencyForbid) {
				return nil, common.DomainErrorWithReasons(common.KindRun, http.StatusConflict, 2,
					"Pipeline Run Concurrency Forbidden",
					"pipeline has an active run; concurrency policy 'forbid' rejects new triggers until they finish")
			}
			return nil, err
		}
	} else {
		// Fallback for stores without the transactional trigger capability
		// (unit-test fakes): sequential resolve-then-insert.
		phase, perr := resolveStartPhase(s, pipelineID)
		if perr != nil {
			return nil, perr
		}
		run.Phase = phase
		if err := s.repo.Create(run); err != nil {
			return nil, err
		}
		for i := range taskRuns {
			taskRuns[i].PipelineRunID = run.ID
			if err := s.taskRepo.Upsert(&taskRuns[i]); err != nil {
				return nil, err
			}
		}
		for i := range approvalRows {
			if err := s.approvalRepo.Create(&approvalRows[i]); err != nil {
				applog.Warnf("run: failed to seed pipeline_approval for %q: %v", approvalRows[i].TaskRunID, err)
			}
		}
	}
	// §5.2：待审批 = 行动项事件，镜像给订阅者（best-effort）。通知在落库
	// 成功之后发出，回滚的触发不会产生幽灵待办。
	if s.notifySink != nil && run.TriggeredBy != "" && len(approvalRows) > 0 {
		taskRunIDs := make([]*uuid.UUID, 0, len(approvalRows))
		for i := range approvalRows {
			taskRunIDs = append(taskRunIDs, approvalRows[i].TaskRunID)
		}
		s.notifyApprovalRequired(run, taskRunIDs)
	}

	// Wrap the resolved spec in the dispatch envelope carrying the CR
	// name/namespace the Runner must use, so the status it streams back
	// routes to this exact run row (ApplyStatus looks up by CRName+target).
	apply := &runnerapi.ApplyPipelineRunPayload{
		Name:      run.CRName,
		Namespace: run.CRNamespace,
		Spec:      *spec,
		// 任务脚本经 SDP_RUN_ID 调 run 作用域上传端点，归属由本行解析。
		RunID: run.ID.String(),
	}
	// Enqueue a durable dispatch job instead of dispatching inline. This
	// decouples run creation from Runner connectivity: if the Runner is
	// momentarily unreachable (or reconnects later), the pending job is
	// redelivered by DrainTarget (on reconnect) and SweepPending (on
	// backoff), and the run stays Pending rather than failing the trigger.
	if err := s.enqueueDispatch(run.ID, targetID, apply); err != nil {
		msg := "failed to enqueue dispatch: " + err.Error()
		if cas, ok := s.repo.(phaseCASStore); ok {
			if _, uerr := cas.TransitionPhase(run.ID,
				[]string{string(runnerapi.PipelineRunPending), string(runnerapi.PipelineRunPendingQueue)},
				runnerapi.PipelineRunFailed, msg, nil); uerr != nil {
				applog.Warnf("run: mark failed after enqueue error for run %s: %v", run.ID, uerr)
			}
		} else {
			run.Phase = runnerapi.PipelineRunFailed
			run.Message = msg
			_ = s.repo.Update(run)
		}
		return nil, err
	}
	return run, nil
}

// buildApprovalRows constructs one Pending PipelineApproval row per
// Approval-type task (§7.4). Rows are returned uninserted; the transactional
// trigger path creates them atomically with the run row, the fallback path
// inserts them sequentially. When the component/org cannot be resolved the
// hub record is skipped (broker-only gating), matching seedApprovals.
func (s *PipelineRunService) buildApprovalRows(run *models.PipelineRun, spec *runnerapi.PipelineRunSpec, componentID, orgID uuid.UUID, haveMeta bool, taskRuns []models.TaskRun) []models.PipelineApproval {
	if s.approvalRepo == nil || s.componentMeta == nil || !haveMeta {
		return nil
	}
	byName := make(map[string]uuid.UUID, len(taskRuns))
	for _, tr := range taskRuns {
		byName[tr.TaskName] = tr.ID
	}
	var rows []models.PipelineApproval
	for _, t := range spec.Tasks {
		if t.Type != runnerapi.TaskTypeApproval {
			continue
		}
		trID, ok := byName[t.Name]
		if !ok {
			applog.Warnf("run: cannot find seeded task_run for approval %q", t.Name)
			continue
		}
		pa := models.PipelineApproval{
			OrgID:       orgID,
			TaskRunID:   &trID,
			ComponentID: componentID,
			Status:      "Pending",
			RequestedBy: run.TriggeredBy,
			// 身份快照从所属 run 复制，不在审批侧重新解析（plans/INITIATED-BY-ME-2026-12-09.md §4.1）。
			RequestedBySub: run.TriggeredBySub,
		}
		// 策略指派（ui-12 §5.1）：环境覆盖档优先、组件默认兜底。Best-effort。
		s.applyApprovalPolicy(componentID, run.EnvironmentID, &pa)
		rows = append(rows, pa)
	}
	return rows
}

// notifyApprovalRequired mirrors the seeded approvals to the notify sink
// (§5.2, best-effort): one action-item mail per approval task. Task names are
// resolved from the run's task rows (the approval row itself carries only the
// TaskRunID).
func (s *PipelineRunService) notifyApprovalRequired(run *models.PipelineRun, taskRunIDs []*uuid.UUID) {
	tasks, err := s.taskRepo.ListByPipelineRunID(run.ID)
	if err != nil {
		applog.Warnf("run: approval notify skipped for run %s: %v", run.ID, err)
		return
	}
	names := make(map[uuid.UUID]string, len(tasks))
	for _, tr := range tasks {
		names[tr.ID] = tr.TaskName
	}
	for _, trID := range taskRunIDs {
		if trID == nil {
			continue
		}
		name, ok := names[*trID]
		if !ok {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					applog.Warnf("run: notify sink panicked on approval seed: %v", r)
				}
			}()
			s.notifySink("approval_required", run.TriggeredBy,
				fmt.Sprintf("[SDP] 待审批：%s / %s", run.CRName, name),
				fmt.Sprintf("任务 %q 等待审批。\n触发人: %s\n时间: %s",
					name, run.TriggeredBy, time.Now().Format(time.RFC3339)))
		}()
	}
}

// resolveStartPhase applies the pipeline's concurrency policy before any
// persistence: Forbid rejects here (409), Queue over-limit yields a
// PendingQueue phase (dispatch job held, SweepQueued wakes it when the
// previous run reaches a terminal phase). Policy/limit read failure fails
// the trigger. (O-41 / F4.2)
func resolveStartPhase(s *PipelineRunService, pipelineID uuid.UUID) (runnerapi.PipelineRunPhase, error) {
	policy, err := s.concurrencyPolicyOf(pipelineID)
	if err != nil {
		return "", err
	}
	if err := s.guardConcurrency(pipelineID, policy); err != nil {
		return "", err
	}
	phase := runnerapi.PipelineRunPending
	if policy == pipelinemodels.ConcurrencyQueue {
		queued, qerr := s.shouldQueue(pipelineID)
		if qerr != nil {
			return "", qerr
		}
		if queued {
			phase = runnerapi.PipelineRunPendingQueue
		}
	}
	return phase, nil
}

// denormalizeOwnership fills run's denormalized ownership columns
// (ui-12 §5.1 环境覆盖档 / §6.3 配额 org 维度，best-effort): org via
// pipeline→component, environment by unique (component, target, namespace).
// Resolution failure/ambiguity leaves columns empty instead of failing the
// trigger; results are reused by seedApprovals to avoid a second query.
func (s *PipelineRunService) denormalizeOwnership(pipelineID, targetID uuid.UUID, ns string, run *models.PipelineRun) (componentID, orgID uuid.UUID, haveMeta bool) {
	if s.componentMeta != nil {
		if cid, oid, err := s.componentMeta.ResolveComponentOrg(pipelineID); err != nil {
			applog.Warnf("run: cannot resolve component/org for pipeline %s: %v", pipelineID, err)
		} else {
			componentID, orgID, haveMeta = cid, oid, true
			run.OrgID = &oid
		}
	}
	if haveMeta && s.environmentMeta != nil {
		if envID, ok := s.environmentMeta.UniqueByComponentTargetNamespace(componentID, targetID, ns); ok {
			run.EnvironmentID = &envID
		}
	}
	return componentID, orgID, haveMeta
}

// seedTaskRuns creates a Pending TaskRun row per DAG node so the UI has
// something to show before the first status update arrives. A failed upsert
// is fatal to the trigger (the run row already exists but is useless without
// its task rows).
func (s *PipelineRunService) seedTaskRuns(run *models.PipelineRun, spec *runnerapi.PipelineRunSpec) error {
	for _, t := range spec.Tasks {
		tr := &models.TaskRun{
			PipelineRunID: run.ID,
			TaskName:      t.Name,
			StageName:     t.Stage,
			Type:          t.Type,
			Phase:         runnerapi.TaskRunPending,
		}
		if err := s.taskRepo.Upsert(tr); err != nil {
			return err
		}
	}
	return nil
}

// seedApprovals creates a Pending PipelineApproval row per Approval-type task
// so the hub owns the audit trail + self-review gate (§7.4). The runner still
// owns the DAG pause (it records status on TaskRun.Status.Approval). If the
// component/org can't be resolved we skip the hub record and fall back to
// broker-only gating rather than failing the trigger.
func (s *PipelineRunService) seedApprovals(run *models.PipelineRun, spec *runnerapi.PipelineRunSpec, componentID, orgID uuid.UUID, haveMeta bool) {
	if s.approvalRepo == nil || s.componentMeta == nil {
		return
	}
	if !haveMeta {
		applog.Warnf("run: cannot resolve component/org for pipeline %s, skipping hub approval records", run.PipelineID)
		return
	}
	for _, t := range spec.Tasks {
		if t.Type != runnerapi.TaskTypeApproval {
			continue
		}
		tr, terr := s.taskRepo.GetByRunAndTaskName(run.ID, t.Name)
		if terr != nil {
			applog.Warnf("run: cannot find task_run for approval %q: %v", t.Name, terr)
			continue
		}
		pa := &models.PipelineApproval{
			OrgID:       orgID,
			RunID:       run.ID,
			PipelineID:  run.PipelineID,
			TaskRunID:   &tr.ID,
			ComponentID: componentID,
			Status:      "Pending",
			RequestedBy: run.TriggeredBy,
			// 身份快照从所属 run 复制，不在审批侧重新解析（plans/INITIATED-BY-ME-2026-12-09.md §4.1）。
			RequestedBySub: run.TriggeredBySub,
		}
		// 策略指派（ui-12 §5.1）：环境覆盖档优先、组件默认兜底，命中
		// 策略时把待决人列表落到审批行，审批中心「待我审批」按该字段
		// 过滤。Best-effort。
		s.applyApprovalPolicy(componentID, run.EnvironmentID, pa)
		if cerr := s.approvalRepo.Create(pa); cerr != nil {
			applog.Warnf("run: failed to seed pipeline_approval for %q: %v", t.Name, cerr)
			continue
		}
		if s.notifySink != nil && run.TriggeredBy != "" {
			// §5.2：待审批 = 行动项事件，镜像给订阅者（best-effort）。
			func() {
				defer func() {
					if r := recover(); r != nil {
						applog.Warnf("run: notify sink panicked on approval seed: %v", r)
					}
				}()
				s.notifySink("approval_required", run.TriggeredBy,
					fmt.Sprintf("[SDP] 待审批：%s / %s", run.CRName, t.Name),
					fmt.Sprintf("任务 %q 等待审批。\n触发人: %s\n时间: %s",
						t.Name, run.TriggeredBy, time.Now().Format(time.RFC3339)))
			}()
		}
	}
}

// ApplyStatus is invoked by the gateway whenever a Runner reports a status
// update for one of our runs. It advances the run's phase and upserts each
// task's progress. Unknown runs (e.g. from a Runner that restarted) are
// ignored so a stray message can't create orphan history.
func (s *PipelineRunService) ApplyStatus(ctx context.Context, targetID uuid.UUID, payload *runnerapi.StatusUpdatePayload) error {
	run, err := s.repo.GetByCRNameTarget(payload.PipelineRunName, targetID)
	if err != nil {
		applog.Infof("run: status for unknown run %s on target %s (ignored): %v", payload.PipelineRunName, targetID, err)
		return nil
	}

	// Generation gate (D4): a rerun deletes the target TaskRun CR and rebuilds
	// it with a fresh UID. Frames queued just before the delete can carry the
	// outgoing UID and a stale terminal phase; if allowed through they would
	// write Failed onto the just-revived run, and ApplyStatusFrame's n==0 guard
	// would then drop every subsequent new-generation frame. Detect such stale
	// tail frames BEFORE ApplyStatusFrame and discard the whole frame. A task
	// is stale when it is still awaiting a fresh generation (rerun endpoint set
	// the flag) and the frame's UID matches the archived outgoing UID. Must be
	// here — inside SaveStatus would already be too late for the run phase.
	var awaiting map[string]string
	if s.generationStore != nil {
		var aerr error
		awaiting, aerr = s.generationStore.AwaitingGenerations(run.ID)
		if aerr != nil {
			applog.Warnf("run: generation gate lookup failed for run %s (failing open): %v", run.ID, aerr)
		}
	}
	if len(awaiting) > 0 {
		for _, ts := range payload.Tasks {
			if ts.UID == "" {
				continue
			}
			if outgoingUID, flagged := awaiting[ts.Name]; flagged && ts.UID == outgoingUID {
				applog.Infof("run: stale generation frame for run %s task %s (uid=%s) discarded", run.ID, ts.Name, ts.UID)
				return nil
			}
		}
	}

	var startTime, completionTime *time.Time
	if payload.StartTime != nil {
		t := payload.StartTime.Time
		startTime = &t
	}
	if payload.CompletionTime != nil {
		t := payload.CompletionTime.Time
		completionTime = &t
	}

	// The frame is written through a phase-guarded UPDATE: a terminal phase is
	// absorbing, so a late non-terminal frame (out-of-order reflux, duplicate
	// delivery) and a duplicate terminal frame both update zero rows instead
	// of rewriting the recorded outcome. The hooks below fire only when the
	// write actually landed — a re-delivered terminal frame no longer re-fires
	// the finished event / notification.
	writtenPhase := run.Phase
	if frameStore, ok := s.repo.(statusFrameStore); ok {
		n, uerr := frameStore.ApplyStatusFrame(run.ID, payload.Phase, payload.Message, startTime, completionTime, terminalRunPhases)
		if uerr != nil {
			return uerr
		}
		if n == 0 {
			applog.Infof("run: status frame for terminal run %s ignored (frame=%s, recorded=%s)", run.ID, payload.Phase, run.Phase)
			return nil
		}
		writtenPhase = payload.Phase
	} else {
		run.Phase = payload.Phase
		run.Message = payload.Message
		run.StartTime = startTime
		run.CompletionTime = completionTime
		if err := s.repo.Update(run); err != nil {
			return err
		}
		writtenPhase = run.Phase
	}

	// run.finished（ui-12 §4.3）：终态落库后通知事件触发器。函数调用无总线；
	// best-effort —— 钩子失败只记日志，不影响状态回写应答。
	if s.finishedHook != nil && isTerminalPhase(writtenPhase) {
		func() {
			defer func() {
				if r := recover(); r != nil {
					applog.Warnf("run: finished hook panicked for run %s: %v", run.ID, r)
				}
			}()
			s.finishedHook(run.PipelineID, string(writtenPhase))
		}()
	}
	// §5.2 邮件订阅镜像（best-effort，绝不影响状态写入）：终态事件按订阅
	// 白名单分发。evt 二分：Failed/Cancelled → run_failed，其余终态 → run_finished。
	if s.notifySink != nil && isTerminalPhase(writtenPhase) && run.TriggeredBy != "" {
		evt := "run_finished"
		if writtenPhase == "Failed" || writtenPhase == "Cancelled" {
			evt = "run_failed"
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					applog.Warnf("run: notify sink panicked for run %s: %v", run.ID, r)
				}
			}()
			s.notifySink(evt, run.TriggeredBy,
				fmt.Sprintf("[SDP] 运行%s：%s（%s）", runPhaseWord(string(writtenPhase)), run.CRName, evt),
				fmt.Sprintf("运行 %s 终态 %s。\n触发人: %s\n时间: %s",
					run.CRName, writtenPhase, run.TriggeredBy, time.Now().Format(time.RFC3339)))
		}()
	}

	for _, ts := range payload.Tasks {
		if err := s.taskRepo.SaveStatus(run.ID, ts); err != nil {
			return err
		}
		// S3: exec-mode Release task with a Canary sub-spec — the deployment
		// Job succeeding means stable+canary workloads are in place; start the
		// hub rollout poller (idempotent). No runner reflux in exec mode.
		s.maybeStartRollout(ctx, run, ts.Name, ts.Phase)
		// G-2：任务 Succeeded 且模板声明了 Produces → 登记制品行，前端制品
		// Tab 才有数据。Best-effort，失败不影响状态回写。
		s.registerProducedArtifacts(run, ts)
		// 灰度回流（RUNNER-REFLUX-SPEC §3 / STATUS #8）：Deploy 型任务的
		// Rollout 快照 → rollout_runs upsert + step_history 追加。Best-effort：
		// 快照是增强数据，落库失败只记日志，绝不影响相位推进。
		if ts.Rollout != nil && s.rolloutStore != nil {
			if tr, terr := s.taskRepo.GetByRunAndTaskName(run.ID, ts.Name); terr == nil && tr != nil {
				if err := s.rolloutStore.UpsertSnapshot(tr.ID, *ts.Rollout, time.Now()); err != nil {
					applog.Warnf("run: rollout snapshot upsert failed for task %q run %s: %v", ts.Name, run.ID, err)
				}
			}
		}
	}
	return nil
}

// Approve records an approver's decision for a paused Approval-type task on
// the hub side (§7.4 audit trail + self-review gate) and then relays it to
// the Runner owning the run's target. The Runner patches the TaskRun's
// Approval status (recording Approver / RejectedBy, advancing to Succeeded
// once RequiredCount approvers sign off, or failing the run on a rejection);
// the resulting phase change is then streamed back via MessageStatusUpdate
// and persisted by ApplyStatus.
func (s *PipelineRunService) Approve(ctx context.Context, pipelineID, runID uuid.UUID, taskName string, approved bool, approver string) error {
	run, err := s.repo.GetByID(runID)
	if err != nil {
		return fmt.Errorf("run %s not found: %w", runID, err)
	}
	if run.PipelineID != pipelineID {
		return fmt.Errorf("run %s does not belong to pipeline %s", runID, pipelineID)
	}
	tr, err := s.taskRepo.GetByRunAndTaskName(runID, taskName)
	if err != nil {
		return fmt.Errorf("task %q is not part of run %s: %w", taskName, runID, err)
	}
	if tr.Type != runnerapi.TaskTypeApproval {
		return fmt.Errorf("task %q is not an approval task (type=%s)", taskName, tr.Type)
	}
	if tr.Phase == runnerapi.TaskRunSucceeded || tr.Phase == runnerapi.TaskRunFailed {
		return fmt.Errorf("task %q has already been decided (phase=%s)", taskName, tr.Phase)
	}
	if approver == "" {
		return fmt.Errorf("approver identity is required")
	}

	// Hub-side state machine + self-review prevention (§7.4). When the
	// approval record isn't available we still relay (broker-only fallback),
	// but when it is we enforce Pending-only transitions and forbid the
	// requester from approving their own run.
	if s.approvalRepo != nil {
		pa, perr := s.approvalRepo.GetByRunAndTask(runID, tr.ID)
		if perr == nil && pa != nil {
			if pa.Status != "Pending" {
				return fmt.Errorf("approval for task %q already decided (status=%s)", taskName, pa.Status)
			}
			// 自审裁定（plans/INITIATED-BY-ME-2026-12-09.md §4.4，用户拍板）：平台管理员 /
			// 组件管理员 / 组件审批人可审批自己发起的运行；因 approval:approve 是一切审批人
			// 的准入权限，该豁免等价于全体合法审批人可自审 —— 原拦截分支只对已被权限中间件
			// 挡住的越权调用生效，故不再 return，改为审计留痕：审计侧直接比对
			// requested_by_sub == approver（两列均已持久化，见 DATA-MODEL §7.4）。
			if pa.RequestedBySub != "" && pa.RequestedBySub == approver {
				applog.Infof("approval: self-approved by requester %s (run %s task %q)", approver, runID, taskName)
			}
		}
	}

	// HUB-CONTROL-PLANE: on the executor track the approval decision is a
	// hub-local state transition — there is no runner to relay it to. Record
	// the audit row, then let the orchestrator either mark the gate Succeeded
	// and enqueue the resume segment, or fail the whole run on rejection
	// (ruling A). No approve control job is created on this track.
	if s.execEnabled {
		if s.approvalRepo != nil {
			if perr := s.recordApprovalDecision(s.approvalRepo, runID, tr.ID, taskName, approved, approver); perr != nil {
				return perr
			}
		}
		if aerr := s.advance(ctx, runID); aerr != nil {
			return fmt.Errorf("advance after approval for run %s: %w", runID, aerr)
		}
		applog.Infof("run: approval decided hub-side for run %s task %q approved=%v by %s", runID, taskName, approved, approver)
		return nil
	}

	payload := &runnerapi.ApproveTaskPayload{
		PipelineRunName: run.CRName,
		TaskName:        taskName,
		Approver:        approver,
		Rejected:        !approved,
	}
	// The decision rides the durable dispatch queue: enqueueing IS the
	// acceptance point. A command landing on a connection-less replica waits
	// in Postgres and the connection-owning replica's pump delivers it, so
	// there is no ErrRunnerOffline path left to lose a decision to.
	raw, merr := json.Marshal(payload)
	if merr != nil {
		return fmt.Errorf("marshal approve payload: %w", merr)
	}
	job := &models.DispatchJob{
		PipelineRunID: run.ID,
		TargetID:      run.TargetID,
		Payload:       datatypes.JSON(raw),
		State:         models.DispatchJobPending,
		Kind:          models.DispatchKindApprove,
	}

	// 双写事务化（#4 收口）：job 入队 + 审批记录置终态在同一事务内提交。
	// 事务提交后才做本副本持连时的立即投递（best-effort，失败由 pump 兜底）——
	// 投递在事务外，回滚不会留下"已投递但无 job"的孤儿命令。
	if s.approveTx != nil {
		if err := s.approveTx.WithinApprovalTx(func(jobs DispatchJobStore, approvals PipelineApprovalStore) error {
			if err := jobs.Create(job); err != nil {
				return fmt.Errorf("enqueue approve job: %w", err)
			}
			return s.recordApprovalDecision(approvals, runID, tr.ID, taskName, approved, approver)
		}); err != nil {
			return err
		}
	} else {
		// 未装配协调器（单测 / 降级形态）：保持旧的两段顺序写。
		if err := s.dispatchRepo.Create(job); err != nil {
			return fmt.Errorf("enqueue approve job: %w", err)
		}
		if s.approvalRepo != nil {
			if err := s.recordApprovalDecision(s.approvalRepo, runID, tr.ID, taskName, approved, approver); err != nil {
				applog.Warnf("approval: audit write after relay failed for run %s task %q: %v", runID, taskName, err)
			}
		}
	}
	if s.dispatcher.HasLocalConn(run.TargetID) {
		if derr := s.tryDeliver(ctx, job.ID); derr != nil {
			applog.Infof("run: immediate approve delivery for run %s deferred (pump/drain will retry): %v", runID, derr)
		}
	}
	applog.Infof("run: approval decision dispatched for run %s task %q approved=%v by %s", runID, taskName, approved, approver)
	return nil
}

// recordApprovalDecision stamps the terminal state onto the Pending approval
// row (DATA-MODEL §7.4). The stamp is a status='Pending' CAS where the store
// supports it, so the decision path and the timeout sweep are mutually
// exclusive — whichever writer claims first owns the row and the loser's
// write lands on zero rows. On the tx path a lost claim returns a coded
// conflict so the whole decision (job + audit) rolls back; on the legacy
// path the job is already created, so the loss is only logged. When no
// approval record exists (broker-only fallback) the job still relays and the
// audit stays untouched.
func (s *PipelineRunService) recordApprovalDecision(approvals PipelineApprovalStore, runID, taskRunID uuid.UUID, taskName string, approved bool, approver string) error {
	pa, perr := approvals.GetByRunAndTask(runID, taskRunID)
	if perr != nil || pa == nil {
		// 无审批记录（broker-only fallback）：job 照发，记录不动。
		return nil
	}
	if pa.Status != "Pending" {
		return errApprovalAlreadyDecided
	}
	now := time.Now()
	status := "Approved"
	if !approved {
		status = "Rejected"
	}
	if claimer, ok := approvals.(approvalClaimStore); ok {
		n, cerr := claimer.ClaimDecision(pa.ID, status, approver, "", now)
		if cerr != nil {
			return cerr
		}
		if n == 0 {
			return errApprovalAlreadyDecided
		}
		return nil
	}
	pa.Status = status
	pa.Approver = approver
	pa.DecidedAt = &now
	return approvals.Update(pa)
}

// ControlRollout relays an operator's progressive-delivery command (pause /
// promote / rollback) for a Release task's Rollout to the Runner owning the
// run's target. Like Approve, the hub only brokers the command — the Runner
// stamps it on the Rollout CR, its reconciler applies it, and the resulting
// phase change streams back via MessageStatusUpdate and is persisted by
// ApplyStatus.
func (s *PipelineRunService) ControlRollout(ctx context.Context, runID uuid.UUID, taskName string, action runnerapi.RolloutAction, operator string) error {
	switch action {
	case runnerapi.RolloutActionPause, runnerapi.RolloutActionPromote, runnerapi.RolloutActionRollback:
	default:
		return fmt.Errorf("unknown rollout action %q (want pause|promote|rollback)", action)
	}
	run, err := s.repo.GetByID(runID)
	if err != nil {
		return fmt.Errorf("run %s not found: %w", runID, err)
	}
	tr, err := s.taskRepo.GetByRunAndTaskName(runID, taskName)
	if err != nil {
		return fmt.Errorf("task %q is not part of run %s: %w", taskName, runID, err)
	}
	if tr.Type != runnerapi.TaskTypeRelease {
		return fmt.Errorf("task %q is not a release task (type=%s)", taskName, tr.Type)
	}

	// Exec track (the only channel): the hub poller owns the rollout — route
	// the command locally. A missing driver is a wiring fault, NOT a reason to
	// fall back to a legacy control Job (no consumer exists on this track);
	// fail loudly so the operator sees the broken control instead of a no-op.
	if s.execEnabled {
		if s.rolloutDriver == nil {
			return fmt.Errorf("rollout control %s for run %s task %q: rollout driver not wired", action, runID, taskName)
		}
		if err := s.rolloutDriver.ControlRollout(tr.ID, action); err != nil {
			return fmt.Errorf("rollout control %s for run %s task %q: %w", action, runID, taskName, err)
		}
		applog.Infof("run: rollout control %s applied on hub for run %s task %q by %s", action, runID, taskName, operator)
		return nil
	}

	payload := &runnerapi.RolloutControlPayload{
		PipelineRunName: run.CRName,
		TaskName:        taskName,
		Action:          action,
		Operator:        operator,
	}
	// Durable queue: the connection-owning replica delivers the command even
	// when this replica does not hold the target's WebSocket. DesiredAction
	// is a spec field, so a redelivery rewrites the same value harmlessly.
	if err := s.enqueueControlJob(ctx, run, models.DispatchKindRollout, payload); err != nil {
		return err
	}
	applog.Infof("run: rollout control %s dispatched for run %s task %q by %s", action, runID, taskName, operator)
	return nil
}

func (s *PipelineRunService) Get(id uuid.UUID) (*models.PipelineRun, error) {
	return s.repo.GetByID(id)
}

func (s *PipelineRunService) ListByPipeline(pipelineID uuid.UUID, p common.Pagination) ([]models.PipelineRun, int64, error) {
	return s.repo.FindByPipelineID(pipelineID, p)
}

// ListAll lists runs across every pipeline — the Run Center's global feed.
// An empty phase means no filtering.
// ListAll returns the cross-pipeline run list (Run Center). phase and
// componentID are optional filters — the zero value means "no filter on this
// dimension". componentID is what lets the console's pipeline list fill its
// 「最近运行」column with a single request instead of one per pipeline.
// ListAll lists runs across all pipelines. assignee="" 不过滤；assignee="me" 时按
// 审批中心同一身份谓词（assigneePendingClause）筛"待我审批"的运行 —— subject 只从
// 认证上下文来，handler 已保证 assignee ∈ {"", "me"}，这里再守一道（plans/
// ASSIGNEE-ME-PENDING-APPROVAL-2026-12-09.md §4.1）。
//
// orgIDs 是组织可见域（#2 收口）：nil = 平台管理员全量；非 nil 时按
// pipeline_runs.org_id IN 过滤（反规范化字段有索引），空集 = 无可见运行
// ——归属解析失败的存量 run（org_id NULL）对普通用户不可见（D6）。
func (s *PipelineRunService) ListAll(p common.Pagination, phase string, componentID uuid.UUID, orgIDs []uuid.UUID, createdAfter *time.Time, triggeredBy, assignee, subject string) ([]models.PipelineRun, int64, error) {
	if assignee != "" && assignee != "me" {
		return nil, 0, fmt.Errorf("assignee 只支持 me")
	}
	if assignee == "me" && subject == "" {
		return nil, 0, fmt.Errorf("assignee=me 须携带登录主体")
	}
	// 空可见域短路：不打 DB，直接空页。
	if orgIDs != nil && len(orgIDs) == 0 {
		return nil, 0, nil
	}
	return s.repo.FindAll(p, phase, componentID, orgIDs, createdAfter, triggeredBy, assignee, subject)
}

func (s *PipelineRunService) ListTasks(runID uuid.UUID) ([]models.TaskRun, error) {
	return s.taskRepo.ListByPipelineRunID(runID)
}

// RecordLogChunk persists a log chunk streamed from a Runner over
// MessageLogChunk. It resolves the (target, pipelineRunName) pair to a hub
// PipelineRun (the same lookup ApplyStatus uses), then appends the chunk to
// that run's task log. Chunks for unknown runs — e.g. a Runner that restarted
// and replays stale output — are ignored so they can't create orphan log
// rows. A run-level chunk (no task name) is stored under the RunLevelLogBucket
// so the console can show init/teardown output that isn't tied to a DAG node.
func (s *PipelineRunService) RecordLogChunk(ctx context.Context, targetID uuid.UUID, payload *runnerapi.LogChunkPayload) error {
	run, err := s.repo.GetByCRNameTarget(payload.PipelineRunName, targetID)
	if err != nil {
		applog.Infof("run: log for unknown run %s on target %s (ignored): %v", payload.PipelineRunName, targetID, err)
		return nil
	}
	taskName := payload.TaskName
	if taskName == "" {
		taskName = models.RunLevelLogBucket
	}
	log := &models.TaskRunLog{
		PipelineRunID: run.ID,
		TaskName:      taskName,
		Stream:        payload.Stream,
		Chunk:         payload.Chunk,
	}
	return s.logRepo.Append(log)
}

// GetLogs returns the ordered log chunks for a (run, task) pair. A run-level
// request (taskName == RunLevelLogBucket) returns the chunks the Runner
// streamed without a task name. The run must exist, otherwise a not-found
// error is returned so the caller knows the run id is wrong rather than
// silently returning an empty page.
func (s *PipelineRunService) GetLogs(runID uuid.UUID, taskName string, p common.Pagination) ([]models.TaskRunLog, int64, error) {
	if _, err := s.repo.GetByID(runID); err != nil {
		return nil, 0, err
	}
	return s.logRepo.ListByRunTask(runID, taskName, p)
}

// StreamLogTail is the SSE cursor read (ui-12 §5.5): run-wide chunks created
// at/after `since`, all tasks. The run must exist (same contract as GetLogs).
func (s *PipelineRunService) StreamLogTail(runID uuid.UUID, since time.Time, limit int) ([]models.TaskRunLog, error) {
	if _, err := s.repo.GetByID(runID); err != nil {
		return nil, err
	}
	return s.logRepo.ListRunTail(runID, since, limit)
}

// targetFreshWindow bounds how stale an agent target's heartbeat may be for
// it to accept dispatch: 60s = 4 missed heartbeats (the runner ticks every
// 15s). The liveness sweep (target service) converges status offline on the
// same evidence, but this check closes the drift window at the moment of
// selection — a target whose status still says online while its heartbeat
// went silent must not receive work (work routed there parks forever: the
// pump has no connection to push to and the runner claim poll never claims
// another target's jobs).
const targetFreshWindow = 60 * time.Second

// targetDispatchable reports whether a target may receive dispatch. An
// agent target (WS heartbeat) must be online with a fresh heartbeat; a
// target without any heartbeat (kubeconfig / ssh — no WS connection, the
// operator sets status) is only gated on the status field.
func targetDispatchable(tg *targetmodels.Target) bool {
	if tg.Status != targetmodels.TargetStatusOnline {
		return false
	}
	return tg.LastHeartbeatAt == nil || time.Since(*tg.LastHeartbeatAt) <= targetFreshWindow
}

// selectTarget resolves the destination target: an explicit targetId must be
// dispatchable; otherwise the first dispatchable target is used. Errors if
// no runner is currently connected.
func (s *PipelineRunService) selectTarget(reqTargetID *uuid.UUID) (uuid.UUID, error) {
	if reqTargetID != nil {
		tg, err := s.targetSvc.Get(*reqTargetID)
		if err != nil {
			return uuid.Nil, err
		}
		if tg.Status != targetmodels.TargetStatusOnline {
			return uuid.Nil, fmt.Errorf("target %q is not online", tg.Name)
		}
		if tg.LastHeartbeatAt != nil && time.Since(*tg.LastHeartbeatAt) > targetFreshWindow {
			return uuid.Nil, fmt.Errorf("target %q heartbeat is stale (last seen %s ago, window %s) — runner likely disconnected",
				tg.Name, time.Since(*tg.LastHeartbeatAt).Truncate(time.Second), targetFreshWindow)
		}
		return tg.ID, nil
	}
	// Walk the online-target list page by page: a fixed first page silently
	// hid every target beyond page 1 from automatic selection.
	const page = 100
	for pageNo := 1; ; pageNo++ {
		online, total, err := s.targetSvc.List(common.Pagination{Page: pageNo, PageSize: page})
		if err != nil {
			return uuid.Nil, err
		}
		for _, tg := range online {
			if targetDispatchable(&tg) {
				return tg.ID, nil
			}
		}
		if int64(pageNo*page) >= total {
			break
		}
	}
	return uuid.Nil, ErrNoOnlineTarget
}

// buildSpec materializes the pipeline's current stages + task templates into
// a runnerapi.PipelineRunSpec, deriving DependsOn across stages per the
// platform's DAG convention (every task in a later stage depends on every
// task in the immediately preceding stage, unless hand-authored).
func (s *PipelineRunService) buildSpec(pipelineID uuid.UUID, req *models.TriggerRequest) (*runnerapi.PipelineRunSpec, error) {
	p, err := s.pipelineRepo.GetByID(pipelineID)
	if err != nil {
		return nil, err
	}
	// §6.1 废弃治理：deprecated 组件禁新触发（历史运行与产物全部保留）。
	if s.componentGuard != nil {
		lc, lerr := s.componentGuard.LifecycleOf(p.ComponentID)
		if lerr != nil {
			return nil, lerr
		}
		if lc == "deprecated" {
			return nil, common.DomainErrorWithReasons(common.KindPipeline, http.StatusConflict, 7,
				"component deprecated",
				"组件已标记为废弃（lifecycle=deprecated），禁止触发新运行；历史运行与制品保留。如需恢复请在组件设置中改回 active。")
		}
	}
	stages, err := s.stageRepo.ListByPipelineID(pipelineID)
	if err != nil {
		return nil, err
	}

	spec := &runnerapi.PipelineRunSpec{
		PipelineRef:     p.Name,
		ProjectID:       p.ComponentID.String(),
		TargetNamespace: req.TargetNamespace,
		TriggeredBy:     req.TriggeredBy,
		// O-39：触发请求可选携带运行级超时，0 = 不限（createRun 落
		// pipeline_runs.timeout_seconds，SweepRunTimeouts 据此清扫）。
		TimeoutSeconds: req.TimeoutSeconds,
	}
	// G-1：执行 Job 必须带部署权限的 SA。runner 侧会在运行命名空间幂等
	// ensure 该 SA + 最小部署 Role/RoleBinding（见 runner ensureRunRBAC）。
	if s.jobServiceAccount != "" {
		spec.ServiceAccountName = s.jobServiceAccount
	}
	if spec.TargetNamespace == "" {
		spec.TargetNamespace = "sdp-run"
	}
	if req.RepoURL != "" {
		spec.Repo = &runnerapi.RepoSource{URL: req.RepoURL, Ref: req.RepoRef, Path: req.RepoPath}
	}
	// N-26：生效参数 = 声明默认 < 变量组 < 组件变量 < 运行输入（triggerParams）。
	eff := s.triggerParams(p, req.Params)
	if len(eff) > 0 {
		spec.Params = eff
	}
	// G-5（hub 半边）：`${KEY}` 文本替换在触发时完成，模板保持静态。
	subst := paramsMap(eff)

	var prevStageTaskNames []string
	for _, stage := range stages {
		templates, err := s.taskTemplateRepo.ListByStageID(stage.ID)
		if err != nil {
			return nil, err
		}
		var stageTaskNames []string
		for _, tpl := range templates {
			task, err := templateToTaskSpec(&tpl, subst)
			if err != nil {
				return nil, err
			}
			task.Stage = stage.Name
			// Hand-authored DependsOn always wins (both cross-stage and
			// serial chaining are skipped for it) — same convention as before.
			handAuthored := len(task.DependsOn) > 0
			// Derive DependsOn from the previous stage only when the task
			// doesn't already declare its own dependencies.
			if !handAuthored && len(prevStageTaskNames) > 0 {
				task.DependsOn = append(task.DependsOn, prevStageTaskNames...)
			}
			// C-06 serial executionMode（原仅做 API↔DB 往返）：serial 阶段内
			// 子任务严格先后 —— 每个任务追加同阶段紧邻前驱依赖。与跨阶段推导
			// 叠加（用 handAuthored 区分，避免上面的推导把它挡掉）。
			if stage.ExecutionMode == pipelinemodels.ExecutionModeSerial &&
				!handAuthored && len(stageTaskNames) > 0 {
				task.DependsOn = append(task.DependsOn, stageTaskNames[len(stageTaskNames)-1])
			}
			spec.Tasks = append(spec.Tasks, *task)
			stageTaskNames = append(stageTaskNames, task.Name)
		}
		prevStageTaskNames = stageTaskNames
	}

	if len(spec.Tasks) == 0 {
		return nil, fmt.Errorf("pipeline %s has no task templates to run", pipelineID)
	}
	return spec, nil
}

// templateToTaskSpec converts a definition-level PipelineTaskTemplate into the
// runner-facing PipelineTaskSpec, decoding the JSON fields stored on the
// template (script args, produces/consumes, retry policy, and the
// type-specific ApprovalConfig / RolloutConfig). params (may be nil) drives
// the hub-side `${KEY}` substitution (G-5).
func templateToTaskSpec(tpl *pipelinemodels.PipelineTaskTemplate, params map[string]string) (*runnerapi.PipelineTaskSpec, error) {
	task := &runnerapi.PipelineTaskSpec{
		Name:           tpl.Name,
		Type:           tpl.Type,
		Image:          substituteParams(tpl.Image, params),
		ScriptPath:     substituteParams(tpl.ScriptPath, params),
		TimeoutSeconds: int64(tpl.TimeoutSeconds),
		Privileged:     tpl.Privileged,
	}
	if err := json.Unmarshal(tpl.ScriptArgs, &task.ScriptArgs); err != nil {
		return nil, fmt.Errorf("task %q scriptArgs: %w", tpl.Name, err)
	}
	task.ScriptArgs = substituteParamsSlice(task.ScriptArgs, params)
	// Build tasks carry an inline command + args; falls back to ScriptPath
	// when Command is empty (script escape hatch).
	if len(tpl.Command) > 0 {
		if err := json.Unmarshal(tpl.Command, &task.Command); err != nil {
			return nil, fmt.Errorf("task %q command: %w", tpl.Name, err)
		}
	}
	task.Command = substituteParamsSlice(task.Command, params)
	if len(tpl.Args) > 0 {
		if err := json.Unmarshal(tpl.Args, &task.Args); err != nil {
			return nil, fmt.Errorf("task %q args: %w", tpl.Name, err)
		}
	}
	task.Args = substituteParamsSlice(task.Args, params)
	if err := json.Unmarshal(tpl.Produces, &task.Produces); err != nil {
		return nil, fmt.Errorf("task %q produces: %w", tpl.Name, err)
	}
	task.Produces = substituteParamsSlice(task.Produces, params)
	if err := json.Unmarshal(tpl.Consumes, &task.Consumes); err != nil {
		return nil, fmt.Errorf("task %q consumes: %w", tpl.Name, err)
	}
	task.Consumes = substituteParamsSlice(task.Consumes, params)
	if len(tpl.RetryPolicy) > 0 && string(tpl.RetryPolicy) != "null" {
		var rp runnerapi.RetryPolicy
		if err := json.Unmarshal(tpl.RetryPolicy, &rp); err != nil {
			return nil, fmt.Errorf("task %q retryPolicy: %w", tpl.Name, err)
		}
		task.RetryPolicy = &rp
	}
	if tpl.Type == runnerapi.TaskTypeApproval && len(tpl.ApprovalConfig) > 0 {
		var ac runnerapi.ApprovalConfig
		if err := json.Unmarshal(tpl.ApprovalConfig, &ac); err != nil {
			return nil, fmt.Errorf("task %q approvalConfig: %w", tpl.Name, err)
		}
		task.ApprovalConfig = &ac
	}
	if tpl.Type == runnerapi.TaskTypeRelease {
		// Canary (progressive rollout) is optional for Release tasks.
		if len(tpl.RolloutConfig) > 0 {
			var rs runnerapi.RolloutSpec
			if err := json.Unmarshal(tpl.RolloutConfig, &rs); err != nil {
				return nil, fmt.Errorf("task %q rolloutConfig: %w", tpl.Name, err)
			}
			task.RolloutSpec = &rs
		}
		// Chart/manifest source + values from parameter management.
		if len(tpl.ReleaseConfig) > 0 {
			var rs runnerapi.ReleaseSpec
			if err := json.Unmarshal(tpl.ReleaseConfig, &rs); err != nil {
				return nil, fmt.Errorf("task %q releaseConfig: %w", tpl.Name, err)
			}
			substituteReleaseSpec(&rs, params)
			task.ReleaseSpec = &rs
		}
	}
	return task, nil
}

// enqueueDispatch persists a pending DispatchJob carrying the exact payload,
// then attempts immediate delivery. A delivery failure (e.g. Runner briefly
// offline) is NOT surfaced as a trigger error: the run stays Pending and the
// job is redelivered later. Only a failure to persist the job itself is fatal.
func (s *PipelineRunService) enqueueDispatch(runID, targetID uuid.UUID, apply *runnerapi.ApplyPipelineRunPayload) error {
	// runner-auth.md §3：per-run 短时效 token 在入队时铸造（所有 dispatch
	// 调用方统一过这里），随 payload 固化、经已鉴权通道/回灌送达，runner 注
	// 入 Job pod（SDP_RUN_TOKEN）。Best-effort：铸造失败只降级到 legacy 声
	// 明集校验路径（warn 可观测），绝不 fail 这次入队。
	if s.runTokenMinter != nil && apply.RunToken == "" {
		if tok, err := s.runTokenMinter.Mint(runID, time.Now()); err != nil {
			applog.Warnf("run: run-token mint failed for run %s (legacy scope fallback): %v", runID, err)
		} else {
			apply.RunToken = tok
		}
	}
	payload, err := json.Marshal(apply)
	if err != nil {
		return fmt.Errorf("marshal dispatch payload: %w", err)
	}
	job := &models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      targetID,
		Payload:       payload,
		Kind:          models.DispatchKindApply,
		// O-41：PendingQueue run 的首个 dispatch job 落 held 态，SweepPending /
		// DrainTarget 跳过它，直到 SweepQueued 唤醒 run 时释放为 pending。
		State: s.dispatchStateForRun(runID),
	}
	// In-hub executor cutover (RUNNER-INHUB §3.4): when the executor track is
	// enabled and the target is a non-agent target, stamp exec_kind so the
	// executor CAS loop (not the WS pump / runner claim) owns this row. Agent
	// targets and deployments without the executor keep the legacy row shape.
	if s.execEnabled {
		job.ExecKind = s.execKindFor(targetID)
	}
	if err := s.dispatchRepo.Create(job); err != nil {
		return err
	}
	if err := s.tryDeliver(context.Background(), job.ID); err != nil {
		// Delivery will be retried; the run itself remains Pending.
		applog.Infof("run: dispatch enqueued, delivery pending for run %s target %s: %v", runID, targetID, err)
	}
	return nil
}

// notifyPending emits the best-effort "work is waiting" signal for a pending
// dispatch job (§2.6 target state). The payload itself is never pushed: the
// Runner pulls it via POST {gateway path}/claims, which settles occupancy
// (MarkDispatching) atomically against this and every other caller. A lost
// signal costs only latency — the Runner's claim poller bounds it — so every
// "failure" here is swallowed by design and the job simply stays pending.
//
// Safe to call concurrently and repeatedly (pump tick, immediate delivery
// after enqueue, reconnect drain, failed-job sweeper): no state is written.
func (s *PipelineRunService) notifyPending(ctx context.Context, jobID uuid.UUID) error {
	job, err := s.dispatchRepo.GetByID(jobID)
	if err != nil {
		return err
	}
	switch job.State {
	case models.DispatchJobDispatched, models.DispatchJobDead:
		return nil // already handed out or retired
	}
	if !s.dispatcher.HasLocalConn(job.TargetID) {
		return nil // signal skipped; claim poller recovers within its interval
	}
	if err := s.dispatcher.NotifyJobs(ctx, job.TargetID); err != nil {
		// Lost signal (dead peer, offline): harmless by design — job stays
		// pending until the claim path picks it up.
		return nil
	}
	return nil
}

// tryDeliver is the legacy push-path entry point, retained as the thin
// notify shim all former call sites (pump, immediate delivery, reconnect
// drain, failed-job sweeper) go through. Its error return keeps the
// sweeper/drain logging shape but no longer distinguishes offline — the
// notify/claim split made delivery failure a non-concept.
func (s *PipelineRunService) tryDeliver(ctx context.Context, jobID uuid.UUID) error {
	return s.notifyPending(ctx, jobID)
}

// DrainTarget redelivers any pending dispatch jobs for a target that just
// (re)connected, so work enqueued while it was offline is not lost.
func (s *PipelineRunService) DrainTarget(ctx context.Context, targetID uuid.UUID) error {
	jobs, err := s.dispatchRepo.ListPendingByTarget(targetID)
	if err != nil {
		return err
	}
	for i := range jobs {
		if err := s.tryDeliver(ctx, jobs[i].ID); err != nil {
			applog.Infof("run: drain delivery failed for job %s: %v", jobs[i].ID, err)
		}
	}
	return nil
}

// enqueueControlJob persists a control command (approve / rollout / rerun /
// cancel) as a durable dispatch job and, when this replica happens to hold
// the target's connection, attempts immediate delivery; otherwise the
// per-replica pending-delivery pump delivers it within one tick. A command
// landing on a connection-less replica therefore waits in Postgres instead
// of failing with ErrRunnerOffline — the control-command counterpart of the
// trigger path's queueing, closing the multi-replica control-plane gap.
func (s *PipelineRunService) enqueueControlJob(ctx context.Context, run *models.PipelineRun, kind models.DispatchJobKind, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal %s payload: %w", kind, err)
	}
	job := &models.DispatchJob{
		PipelineRunID: run.ID,
		TargetID:      run.TargetID,
		Payload:       datatypes.JSON(raw),
		State:         models.DispatchJobPending,
		Kind:          kind,
	}
	if err := s.dispatchRepo.Create(job); err != nil {
		return fmt.Errorf("enqueue %s job: %w", kind, err)
	}
	if s.dispatcher.HasLocalConn(run.TargetID) {
		if derr := s.tryDeliver(ctx, job.ID); derr != nil {
			applog.Infof("run: immediate %s delivery for run %s deferred (pump/drain will retry): %v", kind, run.ID, derr)
		}
	}
	return nil
}

// SetSweepGate installs the background-sweep gate (coordination Role check).
// See the sweepGate field comment.
func (s *PipelineRunService) SetSweepGate(gate func() bool) { s.sweepGate = gate }

// SetExecEnabled flips apply dispatch to the in-hub executor track. See the
// execEnabled field comment for the half-configured-deployment rationale.
func (s *PipelineRunService) SetExecEnabled(enabled bool) { s.execEnabled = enabled }

// execKindFor resolves the execution row stamp for a target: non-agent
// targets execute via the in-hub executor (kubernetes → kubeconfig material,
// vm → ssh material); agent-mode targets keep the legacy WS row (empty stamp)
// until the agent channel retires (RUNNER-INHUB ruling 2, phase 4).
func (s *PipelineRunService) execKindFor(targetID uuid.UUID) models.ExecKind {
	tg, err := s.targetSvc.Get(targetID)
	if err != nil {
		return "" // fail legacy: an unresolvable target keeps the WS row shape
	}
	switch {
	case tg.AccessMode == targetmodels.TargetAccessModeKubeconfig && tg.EnvType == targetmodels.EnvTypeKubernetes:
		return models.ExecKindKubernetes
	case tg.AccessMode == targetmodels.TargetAccessModeSSH && tg.EnvType == targetmodels.EnvTypeVM:
		return models.ExecKindVM
	default:
		return ""
	}
}

// gated reports whether background sweeps may run on this instance.
func (s *PipelineRunService) gated() bool { return s.sweepGate == nil || s.sweepGate() }

// ClaimedJob is one dispatch job handed to a Runner via the HTTP claim
// endpoint: the full apply payload plus the identifiers the Runner mirrors
// back in status reports.
type ClaimedJob struct {
	JobID         uuid.UUID `json:"job_id"`
	PipelineRunID uuid.UUID `json:"pipeline_run_id"`
	// Kind discriminates the payload shape ("apply" | "approve" | "rollout" |
	// "rerun" | "cancel"); empty = legacy apply spec. The Runner routes the
	// payload to the matching handler by this field.
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// ClaimForTarget hands every pending/failed-due dispatch job of a target to
// the caller (Runner pull path — since the §2.6 notify/claim switch the
// AUTHORITATIVE delivery route, not a fallback). It shares MarkDispatching
// occupancy with any other claim caller, so a job is handed out exactly once;
// a claimed job is marked dispatched immediately after the payload is read.
// The response carries the job Kind so the Runner routes each payload to the
// matching handler (apply spec vs approve/rollout/rerun/cancel command).
func (s *PipelineRunService) ClaimForTarget(_ context.Context, targetID uuid.UUID) ([]*ClaimedJob, error) {
	jobs, err := s.dispatchRepo.ListPendingByTarget(targetID)
	if err != nil {
		return nil, err
	}
	var claimed []*ClaimedJob
	for i := range jobs {
		job := jobs[i]
		affected, err := s.dispatchRepo.MarkDispatching(job.ID)
		if err != nil {
			return claimed, err
		}
		if affected == 0 {
			continue // claimed by another claim caller
		}
		if !json.Valid(job.Payload) {
			// Corrupt payload is unrecoverable; retire the job.
			_ = s.dispatchRepo.MarkDead(job.ID, "corrupt payload")
			continue
		}
		if err := s.dispatchRepo.MarkDispatched(job.ID); err != nil {
			return claimed, err
		}
		claimed = append(claimed, &ClaimedJob{
			JobID:         job.ID,
			PipelineRunID: job.PipelineRunID,
			Kind:          string(job.Kind),
			Payload:       json.RawMessage(job.Payload),
		})
	}
	return claimed, nil
}

// SweepPending retries failed dispatch jobs whose backoff has elapsed. It
// blocks until ctx is cancelled (graceful shutdown).
func (s *PipelineRunService) SweepPending(ctx context.Context) {
	ticker := time.NewTicker(s.sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.gated() {
				continue // standby 实例静默跳过，接管后自动恢复
			}
			s.sweepOnce(ctx)
		}
	}
}

func (s *PipelineRunService) sweepOnce(ctx context.Context) {
	s.reapLost()
	jobs, err := s.dispatchRepo.ListDueRetry(time.Now())
	if err != nil {
		applog.Infof("run: dispatch sweep list failed: %v", err)
		return
	}
	for i := range jobs {
		if err := s.tryDeliver(ctx, jobs[i].ID); err != nil {
			applog.Infof("run: dispatch sweep delivery failed for job %s: %v", jobs[i].ID, err)
		}
	}
}

// reapLost reclaims delivery rounds whose outcome is unknown — the post-CAS
// states no other code path re-examines:
//
//   - stale dispatching: the hub won the delivery CAS but died (or lost the
//     DB write) before a terminal mark landed;
//   - stale dispatched: the handoff completed but the payload provably never
//     landed — the run is still in its pre-apply phase. This covers a claim
//     response lost in transit, a WS write into a dead TCP peer, and the
//     runner going offline right after the handoff (reconnect drain only
//     redelivers pending jobs, so without the reaper such a run parks in
//     Pending forever).
//
// Reaped rounds re-enter the normal failed→retry cycle. Runner-side apply is
// idempotent (create-or-update on the PipelineRun CR), so a round that in
// fact landed and is redelivered collapses to a no-op. The consumed attempt
// is honest: the outcome was never confirmed.
func (s *PipelineRunService) reapLost() {
	cutoff := time.Now().Add(-s.deliveryLostTimeout)

	stuck, err := s.dispatchRepo.ListStaleDispatching(cutoff)
	if err != nil {
		applog.Infof("run: lost-delivery reaper list (dispatching) failed: %v", err)
	} else {
		for i := range stuck {
			next := time.Now().Add(dispatchBackoff(stuck[i].Attempts))
			if err := s.dispatchRepo.MarkFailed(stuck[i].ID, "dispatch round lost before confirmation (hub restart?)", next); err != nil {
				applog.Infof("run: lost-delivery reaper mark-failed %s failed: %v", stuck[i].ID, err)
			} else {
				applog.Infof("run: reaped stale dispatching job %s (run %s)", stuck[i].ID, stuck[i].PipelineRunID)
			}
		}
	}

	handedOff, err := s.dispatchRepo.ListStaleDispatched(cutoff)
	if err != nil {
		applog.Infof("run: lost-delivery reaper list (dispatched) failed: %v", err)
		return
	}
	for i := range handedOff {
		run, err := s.repo.GetByID(handedOff[i].PipelineRunID)
		if err != nil {
			applog.Infof("run: lost-delivery reaper run lookup %s failed: %v", handedOff[i].PipelineRunID, err)
			continue
		}
		if run.Phase != runnerapi.PipelineRunPending {
			continue // the runner demonstrably applied it; nothing to recover
		}
		next := time.Now().Add(dispatchBackoff(handedOff[i].Attempts))
		if err := s.dispatchRepo.MarkFailed(handedOff[i].ID, "handoff never landed: run still pre-apply after timeout", next); err != nil {
			applog.Infof("run: lost-delivery reaper requeue %s failed: %v", handedOff[i].ID, err)
		} else {
			applog.Infof("run: reaped stale dispatched job %s (run %s phase %s) for redelivery", handedOff[i].ID, handedOff[i].PipelineRunID, run.Phase)
		}
	}
}

// pendingDeliveryBatch bounds one pump scan so a backlog of pending jobs
// can't turn a tick into an unbounded query.
const pendingDeliveryBatch = 100

// RunPendingDelivery delivers pending (offline-released) dispatch jobs whose
// target connection is held by THIS instance, every interval until ctx is
// cancelled. It runs on EVERY replica — deliberately NOT behind sweepGate:
// the gateway connection registry is per-pod state, so when a trigger lands
// on a replica that does not hold the target's connection, the job is
// released to pending and only the connection-owning replica (master or
// standby alike) can push it. Replicas without the connection skip via the
// local HasLocalConn check without any database writes; MarkDispatching
// occupancy collapses the pump against the claim path, trigger-time push,
// reconnect drain and the failed-job sweeper, so a job is still delivered
// exactly once. This closes the multi-replica delivery gap where a push
// landing on the wrong replica degraded start latency to the Runner's claim
// poll interval (~30s).
func (s *PipelineRunService) RunPendingDelivery(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = s.pendingDeliverIntvl
	}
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
			s.pumpPendingOnce(ctx)
		}
	}
}

func (s *PipelineRunService) pumpPendingOnce(ctx context.Context) {
	jobs, err := s.dispatchRepo.ListPending(pendingDeliveryBatch)
	if err != nil {
		applog.Infof("run: pending delivery list failed: %v", err)
		return
	}
	for i := range jobs {
		job := jobs[i]
		if !s.dispatcher.HasLocalConn(job.TargetID) {
			continue // connection lives on another replica; zero DB writes
		}
		if err := s.tryDeliver(ctx, job.ID); err != nil {
			applog.Infof("run: pending delivery failed for job %s: %v", job.ID, err)
		}
	}
}

// MaxDispatchAttempts is the number of delivery attempts before a dispatch job
// is retired as dead.
const MaxDispatchAttempts = 10

// dispatchBackoff returns the wait before the next retry, growing
// exponentially from 5s and capped at 2m. The offline case never reaches
// this path (ErrNoRunner releases the job back to pending), so the backoff
// only paces genuine transient delivery failures — kept short to converge fast.
func dispatchBackoff(attempts int) time.Duration {
	const base = 5 * time.Second
	const max = 2 * time.Minute
	d := base * time.Duration(1<<uint(attempts-1))
	if d > max {
		d = max
	}
	return d
}

// Progress returns a run's current phase plus its per-task status rows, for
// the console's high-frequency progress polling. It intentionally returns
// status only (not the full pipeline definition) so repeated polls stay cheap.
func (s *PipelineRunService) Progress(runID uuid.UUID) (*models.PipelineRun, []models.TaskRun, error) {
	run, err := s.repo.GetByID(runID)
	if err != nil {
		return nil, nil, err
	}
	tasks, err := s.taskRepo.ListByPipelineRunID(runID)
	if err != nil {
		return nil, nil, err
	}
	return run, tasks, nil
}

// StageProgressRow is one aggregated stage row of GET /runs/:id/stage-progress
// (DATA-MODEL §6.5, 确认新增：derive-on-read，不新增持久化).
type StageProgressRow struct {
	Name          string `json:"name"`
	Sequence      int    `json:"sequence"`
	ExecutionMode string `json:"executionMode"`
	Status        string `json:"status"` // pending | running | succeeded | failed
	Done          int    `json:"done"`
	Total         int    `json:"total"`
}

// StageProgress aggregates a run's TaskRuns by their denormalized StageName and
// joins the pipeline definition's stage metadata (sequence / executionMode).
// StageName 是触发时刻的快照而非外键（见 TaskRun.StageName 注释）：定义在触发后
// 漂移、快照名在定义里已不存在的阶段，会以合成行追加在末尾（Sequence=0、
// executionMode 为空串），不静默丢数据。
func (s *PipelineRunService) StageProgress(runID uuid.UUID) (*models.PipelineRun, []StageProgressRow, error) {
	run, err := s.repo.GetByID(runID)
	if err != nil {
		return nil, nil, err
	}
	tasks, err := s.taskRepo.ListByPipelineRunID(runID)
	if err != nil {
		return nil, nil, err
	}

	// Count tasks per stage name; `order` keeps first-appearance order so
	// synthetic rows (definition drift) come out deterministically.
	type tally struct{ done, failed, running, total int }
	counts := map[string]*tally{}
	var order []string
	for _, t := range tasks {
		if counts[t.StageName] == nil {
			counts[t.StageName] = &tally{}
			order = append(order, t.StageName)
		}
		c := counts[t.StageName]
		c.total++
		switch t.Phase {
		case runnerapi.TaskRunSucceeded, runnerapi.TaskRunFailed, runnerapi.TaskRunSkipped:
			c.done++
			if t.Phase == runnerapi.TaskRunFailed {
				c.failed++
			}
		case runnerapi.TaskRunRunning:
			c.running++
		}
	}

	derive := func(c *tally) string {
		switch {
		case c == nil || c.total == 0:
			return "pending"
		case c.failed > 0:
			return "failed"
		case c.done == c.total:
			return "succeeded"
		case c.done > 0 || c.running > 0:
			return "running"
		default:
			return "pending"
		}
	}

	stages, err := s.stageRepo.ListByPipelineID(run.PipelineID)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]StageProgressRow, 0, len(stages)+len(order))
	seen := map[string]bool{}
	for _, st := range stages {
		seen[st.Name] = true
		c := counts[st.Name]
		row := StageProgressRow{
			Name:          st.Name,
			Sequence:      st.Sequence,
			ExecutionMode: st.ExecutionMode,
			Status:        derive(c),
		}
		if c != nil {
			row.Done, row.Total = c.done, c.total
		}
		rows = append(rows, row)
	}
	// Definition drift: task snapshots that no longer match a defined stage.
	for _, name := range order {
		if seen[name] {
			continue
		}
		rows = append(rows, StageProgressRow{
			Name:   name,
			Status: derive(counts[name]),
			Done:   counts[name].done,
			Total:  counts[name].total,
		})
	}
	return run, rows, nil
}

// Redispatch re-delivers a run whose dispatch job is stuck (failed/dead) or was
// never confirmed delivered. It copies the payload of the run's most recent
// dispatch job into a fresh pending job — so a retry never re-derives a
// possibly-drifted spec — and attempts delivery. A Runner that is offline leaves
// the new job pending; it is delivered on reconnect or by the sweeper, so
// Redispatch itself always succeeds unless the run or its dispatch history is
// missing. A run stuck in Failed is reset to Pending so the console reflects the
// redelivery.
func (s *PipelineRunService) Redispatch(ctx context.Context, runID uuid.UUID) (*models.DispatchJob, error) {
	run, err := s.repo.GetByID(runID)
	if err != nil {
		return nil, err
	}

	// A queued run already owns a held job that the promotion sweep releases
	// exactly once — creating a second pending job here would double-deliver
	// the run the moment the held job is released (and bypass the O-41 quota
	// while queued). Terminal runs have nothing to redeliver either.
	switch run.Phase {
	case runnerapi.PipelineRunPendingQueue:
		return nil, fmt.Errorf("run %s is queued (O-41): its held job is delivered on promotion; redispatch is not applicable", runID)
	case runnerapi.PipelineRunSucceeded, runnerapi.PipelineRunCancelled:
		return nil, fmt.Errorf("run %s is in terminal phase %s; re-trigger the pipeline instead", runID, run.Phase)
	}

	last, err := s.dispatchRepo.LatestByRun(runID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("run %s has no dispatch record; re-trigger the pipeline instead", runID)
		}
		return nil, err
	}

	// Already in flight or confirmed delivered: nothing to redeliver.
	if last.State == models.DispatchJobDispatching || last.State == models.DispatchJobDispatched {
		return last, nil
	}

	// D6: redispatch previously copied last.Payload verbatim, so the rebuilt
	// run inherited the first dispatch's token (dead at a terminal phase, and
	// with the original exp). Mint a fresh token into a copy of the payload so
	// a long run's re-delivery gets a live identity. A mint failure fails the
	// redispatch outright — no fallback to the copied stale token (there is no
	// released runner to stay compatible with). A nil minter means "not wired"
	// (unit-test fakes) and leaves the payload untouched.
	redispatchPayload := last.Payload
	if s.runTokenMinter != nil {
		var apply runnerapi.ApplyPipelineRunPayload
		if err := json.Unmarshal(last.Payload, &apply); err != nil {
			return nil, fmt.Errorf("redispatch %s: decode stored payload: %w", runID, err)
		}
		tok, merr := s.runTokenMinter.Mint(runID, time.Now())
		if merr != nil {
			return nil, fmt.Errorf("redispatch %s: mint run token: %w", runID, merr)
		}
		apply.RunToken = tok
		raw, jerr := json.Marshal(apply)
		if jerr != nil {
			return nil, fmt.Errorf("redispatch %s: re-encode payload: %w", runID, jerr)
		}
		redispatchPayload = raw
	}
	job := &models.DispatchJob{
		PipelineRunID: runID,
		TargetID:      last.TargetID,
		Payload:       redispatchPayload,
		State:         models.DispatchJobPending,
	}
	if err := s.dispatchRepo.Create(job); err != nil {
		return nil, err
	}

	// Reset a stuck (failed) run so the console reflects the redelivery. The
	// reset is a Failed-guarded CAS so it cannot clobber a concurrent
	// transition to a different phase.
	if run.Phase == runnerapi.PipelineRunFailed {
		if cas, ok := s.repo.(phaseCASStore); ok {
			if _, uerr := cas.TransitionPhase(run.ID,
				[]string{string(runnerapi.PipelineRunFailed)},
				runnerapi.PipelineRunPending, "redispatch requested", nil); uerr != nil {
				applog.Infof("run: reset phase on redispatch failed: %v", uerr)
			}
		} else {
			run.Phase = runnerapi.PipelineRunPending
			run.Message = "redispatch requested"
			if err := s.repo.Update(run); err != nil {
				applog.Infof("run: reset phase on redispatch failed: %v", err)
			}
		}
	}

	// Best-effort delivery; an offline Runner leaves the job pending.
	if err := s.tryDeliver(ctx, job.ID); err != nil {
		applog.Infof("run: redispatch enqueued, delivery pending for run %s: %v", runID, err)
	}
	// Return the job's current state (dispatched / pending / failed) so the
	// caller sees the outcome of the redelivery attempt, not the pre-delivery copy.
	return s.dispatchRepo.GetByID(job.ID)
}

// triggerSourceOf stamps the invocation channel onto a run: what the trigger
// service set (cron/webhook/event) wins; everything else is manual.
func triggerSourceOf(req *models.TriggerRequest) string {
	switch req.TriggerSource {
	case "cron", "webhook", "event":
		return req.TriggerSource
	default:
		return "manual"
	}
}

// runPhaseWord maps terminal phases to the 中文邮件标题词（§5.2 通知）。
func runPhaseWord(p string) string {
	switch p {
	case "Succeeded":
		return "成功"
	case "Failed":
		return "失败"
	case "Cancelled":
		return "已取消"
	default:
		return p
	}
}

// isTerminalPhase reports whether a run phase ends the run's lifecycle.
func isTerminalPhase(p runnerapi.PipelineRunPhase) bool {
	return p == runnerapi.PipelineRunSucceeded || p == runnerapi.PipelineRunFailed || p == runnerapi.PipelineRunCancelled
}

// SetRunFinishedHook wires the run.finished event sink (ui-12 §4.3). Nil
// (default) disables event notification.
func (s *PipelineRunService) SetRunFinishedHook(hook func(pipelineID uuid.UUID, phase string)) {
	s.finishedHook = hook
}

// SetNotifySink wires the §5.2 邮件订阅分发口. Nil = feature off.
func (s *PipelineRunService) SetNotifySink(hook func(evt, subject, title, body string)) {
	s.notifySink = hook
}

// SetChangeWindowGuard wires the §5.1 变更窗口闸门. Nil = feature off.
func (s *PipelineRunService) SetChangeWindowGuard(g func() error) {
	s.changeWindowGuard = g
}

// ComponentGuard is the §6.1 治理守卫窄接口：查组件生命周期。
type ComponentGuard interface {
	LifecycleOf(componentID uuid.UUID) (string, error)
}

// SetComponentGuard wires the §6.1 治理守卫. Nil = no governance constraint.
func (s *PipelineRunService) SetComponentGuard(g ComponentGuard) { s.componentGuard = g }
