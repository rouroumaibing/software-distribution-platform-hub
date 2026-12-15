package main

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	config "github.com/rouroumaibing/software-distribution-platform-hub/internal/config"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/coordination"
	pipelinerepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/repository"
	pipelinesvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/platform"
	retentionsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/retention"
	runrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
	runsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
	targetsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/service"

	artifactsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/service"
	artifactstorage "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
)

// runArtifactSource resolves run-scoped artifact uploads to their owning
// component: run → pipeline → component. Server-side attribution only —
// the client never names the component.
type runArtifactSource struct {
	runs  *runrepo.PipelineRunRepository
	pipes *pipelinerepo.PipelineRepository
}

func (s *runArtifactSource) ComponentOfRun(ctx context.Context, runID uuid.UUID) (uuid.UUID, string, error) {
	pid, err := s.runs.PipelineIDOf(ctx, runID)
	if err != nil {
		return uuid.Nil, "", err
	}
	p, err := s.pipes.GetByID(pid)
	if err != nil {
		return uuid.Nil, "", err
	}
	return p.ComponentID, p.Name, nil
}

// retentionBlobDeleter carries the delete-only object-store capability from
// wireArtifactStorage to wireRetentionGC. main.go wires storage before the
// GC (single-threaded startup), so the handoff needs no synchronization.
var retentionBlobDeleter retentionsvc.BlobDeleter

// artifactWiring is the three views of the configured object store: the
// general client, the concrete local driver (for signed routes), and the
// delete-only capability used by retention GC.
type artifactWiring struct {
	client  artifactstorage.Client
	local   *artifactstorage.Local
	deleter artifactsvc.ObjectDeleter
}

// objectDeleterFromDrivers converts concrete driver pointers, never a possibly
// nil interface. A typed-nil pointer stays nil here, so GC cannot mistake an
// unconfigured store for a live one.
func objectDeleterFromDrivers(local *artifactstorage.Local, s3 *artifactstorage.S3) artifactsvc.ObjectDeleter {
	if local != nil {
		return local
	}
	if s3 != nil {
		return s3
	}
	return nil
}

// artifactIdentityDeps carries what the filesystem bootstrap needs for the §7
// cross-restart identity check: the platform settings database (restricted
// key accessors, internal/platform.SettingStore) and the coordination handle
// that serializes the first registration. A nil db opts out — tests only;
// production wiring always supplies it.
type artifactIdentityDeps struct {
	db    *gorm.DB
	coord *coordination.Coordinator
}

// artifactIdentityLeaseWait bounds how long a standby replica waits for the
// master to register a first-start store identity. The lease election itself
// resolves within a renewal cycle or two (2s renewal / 10s TTL), so 30s
// leaves headroom without hanging a boot that will never converge.
const artifactIdentityLeaseWait = 30 * time.Second

// fsIdentityAccess abstracts the restricted platform_settings accessors
// (internal/platform.Load/SaveArtifactFsIdentity) so the decision below is
// testable without a database. save must be compare-and-set: same value is an
// idempotent success, a conflicting value is an error.
type fsIdentityAccess struct {
	load func() (id string, found bool, err error)
	save func(id string) error
}

func platformFsIdentityAccess(db *gorm.DB) fsIdentityAccess {
	return fsIdentityAccess{
		load: func() (string, bool, error) { return platform.LoadArtifactFsIdentity(db) },
		save: func(id string) error { return platform.SaveArtifactFsIdentity(db, id) },
	}
}

// ensureFsStoreIdentity enforces object-storage-switch.md §7: the volume's
// `.store-id` and the platform_settings record must agree before the hub
// serves artifacts.
//
//   - record present + equal → pass.
//   - record present + different → refuse (swapped volume / stale mount).
//   - record read failure → refuse (identity unverifiable; fail-closed).
//   - no record → first start. isMaster == nil (single instance, coordination
//     off) registers immediately; otherwise the replica holding the cluster
//     lease registers, and standbys poll for the record to appear. Every
//     replica derived the same file id from the atomically created marker
//     (storage.ensureStoreID), so the CAS registration is value-idempotent —
//     the lease only serializes who writes, not what is written.
//
// A standby that never sees the lease or the record within wait is refused:
// proceeding would mean serving artifacts off a volume nobody verified.
func ensureFsStoreIdentity(access fsIdentityAccess, isMaster func() bool, fileID string, wait time.Duration) error {
	mismatch := func(dbID string) error {
		return fmt.Errorf("volume .store-id=%s, platform settings record=%s — empty or swapped volume would silently lose artifacts", fileID, dbID)
	}
	id, found, err := access.load()
	if err != nil {
		return fmt.Errorf("identity record cannot be read: %w", err)
	}
	if found {
		if id != fileID {
			return mismatch(id)
		}
		return nil
	}
	deadline := time.Now().Add(wait)
	for {
		if isMaster == nil || isMaster() {
			if err := access.save(fileID); err != nil {
				return fmt.Errorf("identity registration failed: %w", err)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("identity not registered and this replica never held the coordination lease within %s; the lease-holding replica must initialize the store first", wait)
		}
		// 记录可能已被 master 写入：先查再睡，命中即按已登记路径收口。
		if id, found, err := access.load(); err == nil && found {
			if id != fileID {
				return mismatch(id)
			}
			return nil
		}
		time.Sleep(time.Second)
	}
}

// wireArtifactStorage assembles the configured object store plus the concrete
// driver pointers used by routes and by retention GC. The default is the
// filesystem backend (PVC-backed; "local" is kept as a compat alias) — the
// platform ships no object store; "s3" points at customer-provided storage.
// identityDeps carries the §7 cross-restart identity inputs (platform_settings
// accessors + coordination handle); nil db means the caller opts out, which
// only tests should do — production wiring always passes it.
func wireArtifactStorage(cfg *config.Config, identityDeps artifactIdentityDeps) artifactWiring {
	var w artifactWiring
	driver := cfg.ArtifactStoreDriver
	if driver == "" {
		driver = "filesystem"
	}
	switch driver {
	case "s3":
		store, err := artifactstorage.NewS3(artifactstorage.S3Config{
			Endpoint:     cfg.ArtifactStoreEndpoint,
			AccessKey:    cfg.ArtifactStoreAccessKey,
			SecretKey:    cfg.ArtifactStoreSecretKey,
			SessionToken: cfg.ArtifactStoreSessionTok,
			Bucket:       cfg.ArtifactStoreBucket,
			Region:       cfg.ArtifactStoreRegion,
			Secure:       cfg.ArtifactStoreSecure,
		})
		if err != nil {
			applog.Fatalf("hub: invalid artifact S3 config: %v", err)
		}
		w.client = store
		if cfg.ArtifactStoreAutoCreateBucket {
			// The store may lag the hub at start-up; bucket creation must
			// survive the first few seconds of connection refusal.
			var ensureErr error
			for attempt := 1; attempt <= 10; attempt++ {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				ensureErr = store.EnsureBucket(ctx)
				cancel()
				if ensureErr == nil {
					break
				}
				if attempt < 10 {
					time.Sleep(3 * time.Second)
				}
			}
			if ensureErr != nil {
				applog.Fatalf("hub: cannot ensure artifact bucket %q: %v", cfg.ArtifactStoreBucket, ensureErr)
			}
		}
		applog.Infof("hub: artifact storage driver=s3 bucket=%s endpoint=%s", cfg.ArtifactStoreBucket, cfg.ArtifactStoreEndpoint)
	case "filesystem", "local":
		if cfg.ArtifactStoreSignSecret == "" {
			applog.Fatalf("hub: ARTIFACT_STORE_DRIVER=%s requires ARTIFACT_STORE_SIGN_SECRET; GATEWAY_TOKEN is not a substitute", driver)
		}
		store, err := artifactstorage.NewLocal(cfg.ArtifactStoreLocalRoot, cfg.ArtifactStoreSignSecret, cfg.ArtifactStorePublicURL)
		if err != nil {
			applog.Fatalf("hub: cannot init artifact filesystem storage at %s: %v", cfg.ArtifactStoreLocalRoot, err)
		}
		if err := store.Check(context.Background()); err != nil {
			applog.Fatalf("hub: artifact storage root %s failed the startup check: %v", cfg.ArtifactStoreLocalRoot, err)
		}
		// §7 启动自检第 2 条：.store-id 与平台设置记录比对。盘上文件由驱动
		// 原子创建（多副本首启收敛到同一 UUID），这里的 DB 比对拦住"空卷
		// 静默新建"——记录存在而文件不在（错挂空卷）或两者不一致（换卷）
		// 都拒绝启动。首个登记经集群租约串行化。
		// 拓扑例外（SDP_ARTIFACT_IDENTITY_ENFORCE=false，chart 在 pvcEnabled=false
		// 时注入）：制品根是每容器临时目录，身份随容器重建漂移，比对不可能
		// 通过——无持久卷即无可保护之物，跳过比对。
		if cfg.ArtifactIdentityEnforce && identityDeps.db != nil {
			access := platformFsIdentityAccess(identityDeps.db)
			var isMaster func() bool
			if identityDeps.coord != nil {
				coord := identityDeps.coord
				isMaster = func() bool { return coord.Role() == coordination.RoleMaster }
			}
			if err := ensureFsStoreIdentity(access, isMaster, store.StoreID(), artifactIdentityLeaseWait); err != nil {
				applog.Fatalf("hub: artifact store identity check failed: %v", err)
			}
		}
		w.local = store
		w.client = store
		applog.Infof("hub: artifact storage driver=%s root=%s storeID=%s", driver, cfg.ArtifactStoreLocalRoot, store.StoreID())
	default:
		applog.Fatalf("hub: unknown ARTIFACT_STORE_DRIVER %q (want filesystem|s3)", driver)
	}
	// Swapable keeps one stable pointer for every consumer while the admin
	// changes the backing store at runtime. The concrete drivers above are the
	// bootstrap profile; a stored admin profile replaces it in main.
	sw := artifactstorage.NewSwitchable(w.client)
	w.client = sw
	w.deleter = sw
	if w.deleter != nil {
		retentionBlobDeleter = w.deleter
	}
	return w
}

// artifactBackgroundRepo is the metadata surface both background jobs need.
type artifactBackgroundRepo interface {
	artifactsvc.StorageKeySource
	artifactsvc.ExpiredArtifactSource
	artifactsvc.StaleUploadSource
}

// wireArtifactBackground starts the report-only orphan reconciliation and the
// delete-only retention GC. The deleter is explicit and nil when no driver was
// built. sweepGate is the multi-instance leader gate (nil = ungated): both
// jobs scan shared object storage, so only the master replica runs them.
func wireArtifactBackground(ctx context.Context, cfg *config.Config, repo artifactBackgroundRepo, w artifactWiring, sweepGate func() bool) {
	enumerator, ok := w.client.(artifactstorage.Enumerator)
	if sw, isSwitchable := w.client.(*artifactstorage.Switchable); isSwitchable && !sw.SupportsListing() {
		ok = false
	}
	if ok {
		reconciler := artifactsvc.NewArtifactReconciler(repo, enumerator, cfg.ArtifactReconcilePrefix)
		// §11-4 宽限期删除：deleter 由 Switchable 提供（跟随管理员切换，
		// 孤儿总删自当前后端）；deleter 为 nil（存储未配置）时退化为 report-only。
		if w.deleter != nil {
			reconciler = reconciler.WithDeletion(w.deleter, cfg.ArtifactOrphanGrace)
		}
		go reconciler.Run(ctx, cfg.ArtifactReconcileInterval, sweepGate)
		if cfg.ArtifactReconcileInterval > 0 {
			if w.deleter != nil {
				applog.Infof("hub: artifact orphan reconciliation enabled every %s (grace=%s delete)",
					cfg.ArtifactReconcileInterval, cfg.ArtifactOrphanGrace)
			} else {
				applog.Infof("hub: artifact orphan reconciliation enabled every %s (prefix=%q, report-only)",
					cfg.ArtifactReconcileInterval, cfg.ArtifactReconcilePrefix)
			}
		}
	} else if w.client != nil {
		applog.Warnf("hub: artifact storage driver does not support listing — orphan reconciliation (B-16) is skipped, not reported as clean")
	}

	gc := artifactsvc.NewArtifactGC(repo, w.deleter, cfg.ArtifactGCBatch)
	// Lifecycle passes 2/3 (stale uploads + .tmp sweep) follow the concrete
	// filesystem driver, not the switchable: the admin may point uploads at
	// customer S3, but residues already staged on the FS volume still need
	// sweeping.
	if w.local != nil {
		gc.WithLifecycleSweeps(repo, w.local,
			cfg.ArtifactUploadStaleAfter, cfg.ArtifactTmpMaxAge)
	}
	go gc.Run(ctx, cfg.ArtifactGCInterval, sweepGate)
	if cfg.ArtifactGCInterval > 0 {
		batch := cfg.ArtifactGCBatch
		if batch <= 0 {
			batch = artifactsvc.DefaultArtifactGCBatch
		}
		applog.Infof("hub: artifact retention GC enabled every %s (batch=%d, objectStore=%v, lifecycleSweeps=%v)",
			cfg.ArtifactGCInterval, batch, w.deleter != nil, w.local != nil)
	}
}

// wireRetentionGC assembles the data-lifecycle GC from explicit config values.
func wireRetentionGC(ctx context.Context, cfg *config.Config, gdb *gorm.DB) *retentionsvc.RetentionGC {
	gc := retentionsvc.NewRetentionGC(gdb,
		cfg.AuditLogRetentionDays, cfg.RunLogRetentionDays,
		cfg.ArtifactVersionRetention, cfg.RetentionGCBatch)
	if retentionBlobDeleter != nil {
		gc.WithBlobDeleter(retentionBlobDeleter)
	}
	go gc.Run(ctx, cfg.RetentionGCInterval)
	if !gc.Disabled() {
		applog.Infof("hub: data-lifecycle retention GC enabled (auditDays=%d runDays=%d artifactVersions=%d)",
			gc.AuditLogDays, gc.RunLogDays, gc.ArtifactVersions)
	}
	return gc
}

// dispatchHandoffTimeout bounds how long an op may stay in `dispatched`
// (claimed, payload handed to the pull track) without the Runner's running
// report. The Runner reports running within ~1s of a claim, so only a lost
// claim response or a Runner dying mid-handoff lands here; the op fails
// visibly instead of hanging forever.
const dispatchHandoffTimeout = 5 * time.Minute

// queuedClaimTimeout bounds how long a claimable op may stay queued while its
// target is online. A live runner claims within one claim poll, so a
// still-queued op past this window means the runner never claims (old runner
// without the agent_op claim route) — the queued sweep fails it explicitly
// instead of letting it hang forever. Offline targets never reach this sweep:
// their ops wait for the reconnect drain by design.
const queuedClaimTimeout = 10 * time.Minute

// targetHeartbeatFreshness is the online-probe freshness bound; mirrors the
// environment test report's heartbeat freshness semantics.
const targetHeartbeatFreshness = 5 * time.Minute

// agentOpApprovalWindow resolves the approval-timeout sweep window from the
// platform settings KV on every call — a UI change takes effect within one
// sweep tick without a restart. Fail-open: any read failure falls back to the
// 24h default instead of stalling the sweep (窗口挡的是审批停滞，不是不可逆
// 事故；与 changeWindowGuard 的 fail-open 同型).
func agentOpApprovalWindow(store platform.SettingStore) time.Duration {
	d, err := platform.LoadAgentOpApprovalTimeout(store)
	if err != nil {
		applog.Infof("agentop: approval timeout setting read failed, using default: %v", err)
		return platform.DefaultAgentOpApprovalTimeout
	}
	return d
}

// wireAgentOpReconciliation runs the best-effort timeout sweeps for the agent
// operation ledger: queued (claim never taken on an online target), claim
// handoff (dispatched), upgrade (running), approval (pending_approval).
func wireAgentOpReconciliation(ctx context.Context, agentOpSvc *targetsvc.AgentOpService, targetSvc *targetsvc.TargetService, settingStore platform.SettingStore, sweepGate func() bool) {
	probe := func(targetID uuid.UUID) (bool, string) {
		tg, err := targetSvc.Get(targetID)
		if err != nil || tg == nil {
			return false, ""
		}
		online := tg.Status == targetmodels.TargetStatusOnline &&
			tg.LastHeartbeatAt != nil && time.Since(*tg.LastHeartbeatAt) < targetHeartbeatFreshness
		return online, tg.AgentVersion
	}
	agentOpSvc.SetOnlineProbe(probe)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if sweepGate != nil && !sweepGate() {
					continue // standby 实例静默跳过，接管后自动恢复
				}
				if err := agentOpSvc.SweepQueuedTimeouts(ctx, queuedClaimTimeout); err != nil {
					applog.Infof("agentop: queued timeout sweep: %v", err)
				}
				if err := agentOpSvc.SweepDispatchTimeouts(ctx, dispatchHandoffTimeout); err != nil {
					applog.Infof("agentop: dispatch timeout sweep: %v", err)
				}
				if err := agentOpSvc.SweepUpgradeTimeouts(ctx, 15*time.Minute); err != nil {
					applog.Infof("agentop: upgrade timeout sweep: %v", err)
				}
				if err := agentOpSvc.SweepApprovalTimeouts(ctx, agentOpApprovalWindow(settingStore)); err != nil {
					applog.Infof("agentop: approval timeout sweep: %v", err)
				}
			}
		}
	}()
}

// changeWindowGuard reads platform settings on every trigger so a window
// change takes effect without a restart. A read failure is fail-open: this
// guard controls timing, so blocking all triggers on a DB fault widens the
// blast radius.
func changeWindowGuard(store platform.SettingStore) func() error {
	return func() error {
		cw, err := platform.LoadChangeWindow(store)
		if err != nil {
			applog.Warnf("platform: change window read failed, allowing trigger: %v", err)
			return nil
		}
		if platform.InWindow(cw, time.Now()) {
			return nil
		}
		return common.DomainErrorWithReasons(common.KindPipeline, http.StatusConflict, 6,
			"outside the change window",
			fmt.Sprintf("当前不在变更窗口内（%s–%s，星期 %v），触发已被平台变更窗口拦截",
				cw.Start, cw.End, cw.Weekdays))
	}
}

// runServiceDeps groups the required stores and the explicitly wired optional
// collaborators for the run service. Interfaces mirror the run service's own
// narrow ports, so the wiring layer owns no business logic.
type runServiceDeps struct {
	gdb              *gorm.DB
	runRepo          runsvc.PipelineRunStore
	taskRepo         runsvc.TaskRunStore
	generationStore  runsvc.GenerationStore
	pipelineRepo     runsvc.PipelineDefStore
	stageRepo        runsvc.StageStore
	taskTemplateRepo runsvc.TaskTemplateStore
	targetSvc        runsvc.TargetStore
	dispatcher       runsvc.Dispatcher
	dispatchRepo     runsvc.DispatchJobStore
	logRepo          runsvc.LogStore
	approvalRepo     runsvc.PipelineApprovalStore
	approvalPolicies runsvc.ApprovalPolicyStore
	componentMeta    runsvc.ComponentMetaStore
	rolloutStore     runsvc.RolloutSnapshotStore
	// approveTx：approve 双写事务化（#4 收口）。nil（单测/降级形态）保持旧顺序写。
	approveTx      runsvc.ApproveTxCoordinator
	envMeta        runsvc.EnvironmentMetaStore
	production     runsvc.ProductionPolicy
	artifacts      runsvc.ArtifactRegistry
	vars           runsvc.VarSource
	componentGuard runsvc.ComponentGuard
	// runTokenMinter：per-run 短时效 token 铸造器（runner-auth.md §3）。
	// nil（未配置密钥且 dev 随机密钥被禁用等形态）= 不下发 token，签发端
	// 点降级 legacy 声明集校验路径。
	runTokenMinter *runtoken.Minter
	notifySink     func(evt, subject, title, body string)
	// sweepGate 由协调框架装配方注入（Role()==master），nil = 无条件执行。
	sweepGate    func() bool
	settingStore platform.SettingStore
	triggerRepo  pipelinesvc.TriggerStore
}

// wirePipelineRuntime builds the run service from one explicit Options bundle
// and starts its background loops. finishedHook is late-bound after the
// trigger service exists, breaking the trigger ↔ run construction cycle
// without a setter on the run service itself.
func wirePipelineRuntime(ctx context.Context, cfg *config.Config, deps runServiceDeps) (*runsvc.PipelineRunService, *pipelinesvc.TriggerService) {
	var finishedHook func(uuid.UUID, string)
	opts := runsvc.PipelineRunOptions{
		RolloutRefluxEnabled:          true,
		RolloutStore:                  deps.rolloutStore,
		EnvironmentAttributionEnabled: true,
		EnvironmentMetaStore:          deps.envMeta,
		ProductionApprovalEnabled:     true,
		ProductionPolicy:              deps.production,
		ArtifactRegistrationEnabled:   true,
		ArtifactRegistry:              deps.artifacts,
		VariableTierResolutionEnabled: true,
		VarSource:                     deps.vars,
		ApprovalPolicyEnabled:         true,
		ApprovalPolicyStore:           deps.approvalPolicies,
		ComponentGovernanceEnabled:    true,
		ComponentGuard:                deps.componentGuard,
		ChangeWindowGuardEnabled:      true,
		ChangeWindowGuard:             changeWindowGuard(deps.settingStore),
		RunFinishedHookEnabled:        true,
		RunFinishedHook: func(id uuid.UUID, phase string) {
			if finishedHook != nil {
				finishedHook(id, phase)
			}
		},
		NotifyEnabled:       true,
		NotifySink:          deps.notifySink,
		JobServiceAccount:   cfg.JobServiceAccount,
		RunConcurrencyLimit: cfg.RunConcurrencyLimit,

		PendingDeliveryInterval: cfg.PendingDeliveryInterval,
		DeliveryLostTimeout:     cfg.DispatchDeliveryTimeout,
	}
	runSvc, err := runsvc.NewPipelineRunServiceWithOptions(deps.runRepo, deps.taskRepo,
		deps.pipelineRepo, deps.stageRepo, deps.taskTemplateRepo, deps.targetSvc,
		deps.dispatcher, deps.dispatchRepo, deps.logRepo, deps.approvalRepo,
		deps.componentMeta, opts)
	if err != nil {
		applog.Fatalf("hub: pipeline run policy invalid: %v", err)
	}
	// runner-auth.md §3：per-run token 铸造器随装配注入（nil = 跳过，签发
	// 端点降级 legacy 声明集路径）。
	runSvc.SetRunTokenMinter(deps.runTokenMinter)
	// rerun #30：代际归档/历史/代际门持久化面；同一 TaskRunRepository 实例。
	if deps.generationStore != nil {
		runSvc.SetGenerationStore(deps.generationStore)
	}
	applog.Infof("hub: pipeline run service policy: %s", runSvc.PolicySummary())

	if deps.sweepGate != nil {
		runSvc.SetSweepGate(deps.sweepGate)
	}
	if deps.approveTx != nil {
		runSvc.SetApproveTxCoordinator(deps.approveTx)
	}

	go runSvc.SweepPending(ctx)
	// 每实例 pending 投递泵：刻意不挂 sweepGate（连接注册表是 Pod 本地态，
	// 连接持有方可能是 standby）——见 RunPendingDelivery 注释。
	go runSvc.RunPendingDelivery(ctx, cfg.PendingDeliveryInterval)
	go runSvc.RunApprovalTimeouts(ctx, cfg.ApprovalTimeoutInterval)
	go runSvc.RunBackground(ctx, cfg.RunSweepInterval)

	triggerSvc := pipelinesvc.NewTriggerService(deps.triggerRepo, deps.gdb, runSvc)
	finishedHook = triggerSvc.EvaluateRunFinished
	triggerSvc.StartScheduler(ctx, cfg.TriggerTickInterval)
	return runSvc, triggerSvc
}
