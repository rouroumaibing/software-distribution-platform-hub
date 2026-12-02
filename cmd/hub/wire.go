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
	pipelinerepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/repository"
	pipelinesvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/platform"
	retentionsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/retention"
	runrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
	runsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/service"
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

// wireArtifactStorage assembles the configured object store plus the concrete
// driver pointers used by routes and by retention GC. The default is the
// filesystem backend (PVC-backed; "local" is kept as a compat alias) — the
// platform ships no object store; "s3" points at customer-provided storage.
func wireArtifactStorage(cfg *config.Config) artifactWiring {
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
	go gc.Run(ctx, cfg.RetentionGCInterval)
	if !gc.Disabled() {
		applog.Infof("hub: data-lifecycle retention GC enabled (auditDays=%d runDays=%d artifactVersions=%d)",
			gc.AuditLogDays, gc.RunLogDays, gc.ArtifactVersions)
	}
	return gc
}

// wireAgentOpReconciliation runs the two best-effort timeout sweeps for the
// agent operation ledger.
func wireAgentOpReconciliation(ctx context.Context, agentOpSvc *targetsvc.AgentOpService, sweepGate func() bool) {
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
				if err := agentOpSvc.SweepUpgradeTimeouts(ctx, 15*time.Minute); err != nil {
					applog.Infof("agentop: upgrade timeout sweep: %v", err)
				}
				if err := agentOpSvc.SweepApprovalTimeouts(ctx, 24*time.Hour); err != nil {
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
	envMeta          runsvc.EnvironmentMetaStore
	production       runsvc.ProductionPolicy
	artifacts        runsvc.ArtifactRegistry
	vars             runsvc.VarSource
	componentGuard   runsvc.ComponentGuard
	notifySink       func(evt, subject, title, body string)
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
	}
	runSvc, err := runsvc.NewPipelineRunServiceWithOptions(deps.runRepo, deps.taskRepo,
		deps.pipelineRepo, deps.stageRepo, deps.taskTemplateRepo, deps.targetSvc,
		deps.dispatcher, deps.dispatchRepo, deps.logRepo, deps.approvalRepo,
		deps.componentMeta, opts)
	if err != nil {
		applog.Fatalf("hub: pipeline run policy invalid: %v", err)
	}
	applog.Infof("hub: pipeline run service policy: %s", runSvc.PolicySummary())

	if deps.sweepGate != nil {
		runSvc.SetSweepGate(deps.sweepGate)
	}

	go runSvc.SweepPending(ctx)
	go runSvc.RunApprovalTimeouts(ctx, cfg.ApprovalTimeoutInterval)
	go runSvc.RunBackground(ctx, cfg.RunSweepInterval)

	triggerSvc := pipelinesvc.NewTriggerService(deps.triggerRepo, deps.gdb, runSvc)
	finishedHook = triggerSvc.EvaluateRunFinished
	triggerSvc.StartScheduler(ctx, cfg.TriggerTickInterval)
	return runSvc, triggerSvc
}
