package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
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
	// RunConcurrencyLimit <= 0 falls back to DefaultRunConcurrencyLimit.
	RunConcurrencyLimit int
	// RunDefaultTimeout is the effective run-level timeout for runs created
	// with timeout_seconds = 0 (hub#105): "no limit" is replaced by "use the
	// platform default". <= 0 falls back to DefaultRunTimeout.
	RunDefaultTimeout time.Duration
	// SweepInterval <= 0 uses the 15s default.
	SweepInterval time.Duration

	// The collaborators below have a well-defined nil meaning (no *Enabled
	// switch is needed): nil = the feature is off in this deployment shape.
	// Production always sets them; test fixtures leave them nil.
	//
	// RunTokenMinter mints the per-run short-lived token (runner-auth.md
	// §3); nil = no tokens are issued and signing falls back to the legacy
	// declared-set path.
	RunTokenMinter *runtoken.Minter
	// ApproveTxCoordinator runs the approve dual-write in one transaction
	// (#4); nil = legacy sequential writes.
	ApproveTxCoordinator ApproveTxCoordinator
	// SweepGate is the multi-instance leader gate for background sweeps;
	// nil = sweeps run unconditionally.
	SweepGate func() bool
	// ConfigPinner pins the component_env_configs version a run uses at trigger
	// time (run.ConfigSnapshotID); nil = runs are created without a config pin.
	ConfigPinner ConfigPinner
	// ExecWake pokes the in-hub executor so it claims a freshly pending
	// dispatch row immediately instead of waiting for its next tick (#49).
	// nil = the executor only runs on its ticker (test fixtures).
	ExecWake func()
}

// Summary renders the effective policy for the startup log.
func (o PipelineRunOptions) Summary() string {
	return fmt.Sprintf(
		"productionApproval=%t approvalPolicy=%t changeWindow=%t componentGovernance=%t "+
			"variableTiers=%t artifactRegistration=%t rolloutReflux=%t envAttribution=%t "+
			"finishedHook=%t notify=%t concurrency=%d sweep=%s "+
			"runToken=%t approveTx=%t sweepGate=%t execWake=%t",
		o.ProductionApprovalEnabled, o.ApprovalPolicyEnabled, o.ChangeWindowGuardEnabled,
		o.ComponentGovernanceEnabled, o.VariableTierResolutionEnabled, o.ArtifactRegistrationEnabled,
		o.RolloutRefluxEnabled, o.EnvironmentAttributionEnabled, o.RunFinishedHookEnabled,
		o.NotifyEnabled, o.RunConcurrencyLimit, o.SweepInterval,
		o.RunTokenMinter != nil, o.ApproveTxCoordinator != nil, o.SweepGate != nil,
		o.ExecWake != nil)
}

// PipelineRunService intentionally does NOT satisfy common.CRUDService —
// a run isn't created from arbitrary user JSON (it's assembled server-side
// from a Pipeline's current stages/tasks + target), and Delete
// isn't a normal operation on history. Handler wires these methods by hand.
type PipelineRunService struct {
	repo             PipelineRunStore
	taskRepo         TaskRunStore
	pipelineRepo     PipelineDefStore
	varSource        VarSource
	stageRepo        StageStore
	taskTemplateRepo TaskTemplateStore
	dispatchRepo     DispatchJobStore
	logRepo          LogStore
	approvalRepo     PipelineApprovalStore
	componentMeta    ComponentMetaStore
	environmentMeta  EnvironmentMetaStore
	configPinner     ConfigPinner

	runConcurrencyLimit int
	runDefaultTimeout   time.Duration
	productionPolicy    ProductionPolicy
	finishedHook        func(pipelineID uuid.UUID, phase string)
	notifySink          func(evt, subject, title, body string)
	changeWindowGuard   func() error
	componentGuard      ComponentGuard
	approvalPolicyStore ApprovalPolicyStore
	artifactRegistry    ArtifactRegistry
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

	// execWake 唤醒 in-hub executor 立即领取新落 pending 的 dispatch 行（#49）。
	// nil = 未装配（单测），executor 只按 ticker 轮询。装配方在 executor 构造后
	// 经 SetExecWake 注入（executor 依赖本服务的 token minter，构造顺序在后）。
	execWake func()

	// masterHint reports the presumed master PodIP so ControlRollout can
	// forward a standby's request to the replica that owns the Controllers
	// (hub#119/hub#120c). Nil when coordination is off.
	masterHint func() string

	// rolloutForward relays a rollout control command to the master replica
	// over the pod network (hub#120c). Nil = forwarding disabled (tests /
	// coordination off), in which case a standby refuses with 409 + hint.
	rolloutForward RolloutForwarder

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

// ApproveTxCoordinator runs the approve dual-write (dispatch job enqueue +
// approval record terminal state) inside ONE database transaction (#4 收口)。
// 旧路径两写独立：审批记录写失败仅 Warn，决策已入队而记录停留 Pending ——
// "Approved-but-ungranted" 的可重试窗口。事务化后任一写失败整体回滚，
// 决策未被接受，客户端重试即从头走。真实装配 = *gorm.DB.Transaction 重建
// 两个 tx 作用域 repo；单测用同步执行 fn 的 fake 覆盖顺序语义。
type ApproveTxCoordinator interface {
	WithinApprovalTx(fn func(jobs DispatchJobStore, approvals PipelineApprovalStore) error) error
}

// NewPipelineRunServiceWithOptions builds a service from one explicit policy
// bundle. Each enabled switch must carry its dependency; disabled switches
// leave the field nil, preserving the established no-op behavior.
func NewPipelineRunServiceWithOptions(
	repo PipelineRunStore,
	taskRepo TaskRunStore,
	pipelineRepo PipelineDefStore,
	stageRepo StageStore,
	taskTemplateRepo TaskTemplateStore,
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
		dispatchRepo:        dispatchRepo,
		logRepo:             logRepo,
		approvalRepo:        approvalRepo,
		componentMeta:       componentMeta,
		sweepInterval:       sweepInterval,
		runConcurrencyLimit: opts.RunConcurrencyLimit,
		runDefaultTimeout:   opts.RunDefaultTimeout,
		policySummary:       opts.Summary(),
		runTokenMinter:      opts.RunTokenMinter,
		approveTx:           opts.ApproveTxCoordinator,
		sweepGate:           opts.SweepGate,
		execWake:            opts.ExecWake,
		configPinner:        opts.ConfigPinner,
		rolloutRuntimeState: rolloutRuntimeState{},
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

// SetExecWake installs the executor wake hook after construction. The
// executor depends on this service's token minter and is therefore built
// later in main; this setter closes that cycle (#49).
func (s *PipelineRunService) SetExecWake(fn func()) { s.execWake = fn }

// SetMasterHint installs the coordinator's master-address lookup after
// construction (hub#119). ControlRollout uses it to forward a standby's
// command to the master (hub#120c) or, when forwarding is not wired, to tell
// the client which replica to retry on.
func (s *PipelineRunService) SetMasterHint(fn func() string) { s.masterHint = fn }

// RolloutForwarder relays a rollout control command to the master replica.
// The browser can only reach the hub through the Envoy HTTPRoute → Service,
// which load-balances across replicas; the master's PodIP is not routable
// from outside the cluster. So a standby that receives a control command
// forwards it over the pod network instead of asking the client to retry
// (hub#120c). master is the hint's PodIP; the implementer owns the scheme,
// port and TLS handling.
type RolloutForwarder interface {
	ForwardRolloutControl(ctx context.Context, master string, runID uuid.UUID, taskName string, action runnerapi.RolloutAction, operator string) error
}

// SetRolloutForwarder installs the pod-network forwarder (hub#120c).
func (s *PipelineRunService) SetRolloutForwarder(f RolloutForwarder) { s.rolloutForward = f }

// wakeExecutor pokes the executor after a dispatch row becomes claimable.
// Safe to call with the hook unset (test fixtures) and never blocks.
func (s *PipelineRunService) wakeExecutor() {
	if s.execWake != nil {
		s.execWake()
	}
}
