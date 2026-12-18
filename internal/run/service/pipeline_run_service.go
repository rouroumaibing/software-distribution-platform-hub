package service

import (
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"
)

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
	s := &PipelineRunService{
		repo:                repo,
		taskRepo:            taskRepo,
		pipelineRepo:        pipelineRepo,
		stageRepo:           stageRepo,
		taskTemplateRepo:    taskTemplateRepo,
		targetSvc:           targetSvc,
		dispatchRepo:        dispatchRepo,
		logRepo:             logRepo,
		approvalRepo:        approvalRepo,
		componentMeta:       componentMeta,
		sweepInterval:       sweepInterval,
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
	dispatchRepo DispatchJobStore,
	logRepo LogStore,
	approvalRepo PipelineApprovalStore,
	componentMeta ComponentMetaStore,
) *PipelineRunService {
	s, err := NewPipelineRunServiceWithOptions(repo, taskRepo, pipelineRepo, stageRepo,
		taskTemplateRepo, targetSvc, dispatchRepo, logRepo, approvalRepo,
		componentMeta, PipelineRunOptions{})
	if err != nil {
		panic(err) // unreachable: zero options enables nothing
	}
	return s
}
