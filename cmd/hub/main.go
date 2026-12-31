// Command hub is the control plane for the software distribution platform:
// a Gin HTTP API. It wires the DB, all domain services/handlers, OIDC auth
// (optional in dev), and the in-hub executor, then serves /api/v1.
package main

import (
	"context"
	"fmt"
	"net/http"
	_ "net/http/pprof" // registers pprof handlers on http.DefaultServeMux
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/health"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/metrics"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/notification"
	_ "github.com/rouroumaibing/software-distribution-platform-hub/swagger"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/platform"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/platform/objectstore"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/realmsettings"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runtoken"

	artifacthandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/handler"
	artifactrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/repository"
	artifactsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/service"
	artifactstorage "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/storage"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/auth"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/cascade"
	cataloghandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/handler"
	catalogrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/repository"
	catalogsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/service"
	componenthandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/handler"
	componentrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
	componentsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/service"
	config "github.com/rouroumaibing/software-distribution-platform-hub/internal/config"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/coordination"
	credhandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/handler"
	credrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/repository"
	credsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/db"
	envhandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/handler"
	envrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/repository"
	envsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/service"
	envgrouphandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/environmentgroup/handler"
	envgrouprepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/environmentgroup/repository"
	envgroupsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/environmentgroup/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/executor"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/k8srbac"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	orghandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/org/handler"
	orgrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/org/repository"
	orgsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/org/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/packageversion"
	permhandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/handler"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	permbrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/repository"
	permrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/repository"
	permissionsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
	pipelinehandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/handler"
	pipelinerepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/repository"
	pipelinesvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/rollout"
	runhandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/handler"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
	runsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/service"
	searchhandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/search/handler"
	searchrepo "github.com/rouroumaibing/software-distribution-platform-hub/internal/search/repository"
	searchsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/search/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/session"
)

// Build identity, injected via -ldflags -X at package time (build/hub/build.sh).
// buildVersion mirrors the deployable image tag (SemVer.stamp) so /metrics and
// the version matrix tell the same story as the artifact that is running; the
// "dev" defaults keep plain `go build` runs honest.
var (
	buildVersion = "dev"
	buildDate    = "dev"
)

// @title           Software Distribution Platform Hub API
// @version         1.0
// @description     Control plane API for the K8s software distribution platform: orgs, catalogs, components, pipelines, runs, targets and permissions.
// @termsOfService  http://swagger.io/terms/
// @contact.name    Platform Team
// @host            localhost:8080
// @BasePath        /api/v1
// @securityDefinitions.apikey  BearerAuth
// @in              header
// @name            Authorization

// runKeyScopeAdapter adapts PipelineRunService.DeclaredKeysForRun onto the
// artifact service's RunKeyScope interface (runner-auth.md §4) — the name
// differs so the run-side method can carry its own doc; the artifact domain
// never imports the run stack.
type runKeyScopeAdapter struct{ svc *runsvc.PipelineRunService }

func (a runKeyScopeAdapter) DeclaredKeys(ctx context.Context, runID uuid.UUID) ([]string, error) {
	return a.svc.DeclaredKeysForRun(ctx, runID)
}

func main() {
	applog.Init()
	defer applog.Flush()

	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		applog.Fatalf("hub: invalid configuration: %v", err)
	}
	applog.Infof("hub: auth mode=oidc (issuer=%s)", cfg.KeycloakIssuer)

	gdb, err := db.Open(cfg.DBConfig())
	if err != nil {
		applog.Fatalf("hub: failed to open db: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// hub 协调框架（coordination-design.md）：共享 PG 租约两级选主。未启用时
	// 不装配任何协调件，行为与单实例现状等价（§2.8 退化）。分片业务经
	// coord.AttachWorkload 挂接（ShardSource/TaskConsumer，§2.6 待裁定）。
	var coord *coordination.Coordinator
	if cfg.DualClusterEnabled {
		if cfg.CoordinationClusterID == "" {
			applog.Fatalf("hub: ENABLE_DUALCLUSTER=true requires SDP_CLUSTER_ID")
		}
		coord = coordination.NewCoordinator(gdb, coordination.Options{
			ClusterID:       cfg.CoordinationClusterID,
			PodIP:           coordination.ResolvePodIP(),
			HTTPPort:        hubPort(cfg.Addr),
			RenewalInterval: cfg.CoordinationRenewalInterval,
			LeaseTTL:        cfg.CoordinationLeaseTTL,
			HeartbeatWindow: cfg.CoordinationHeartbeatWindow,
			StaleHorizon:    cfg.CoordinationStaleHorizon,
			ShardCount:      cfg.CoordinationShardCount,
		})
		go func() {
			if err := coord.Run(ctx); err != nil && ctx.Err() == nil {
				applog.Errorf("coordination: run loop exited: %v", err)
			}
		}()
		applog.Infof("coordination: enabled (cluster %s, pod %s, renewal %s, ttl %s)",
			cfg.CoordinationClusterID, coordination.ResolvePodIP(),
			cfg.CoordinationRenewalInterval, cfg.CoordinationLeaseTTL)
	}

	// --- repositories -------------------------------------------------------
	orgRepo := orgrepo.NewOrgRepository(gdb)
	serviceGroupRepo := catalogrepo.NewServiceGroupRepository(gdb)
	catalogRepo := catalogrepo.NewServiceRepository(gdb)
	componentRepo := componentrepo.NewComponentRepository(gdb)
	envConfigRepo := componentrepo.NewEnvConfigRepository(gdb)
	envRepo := envrepo.NewEnvironmentRepository(gdb)
	credRepo := credrepo.NewCredentialRepository(gdb)
	envGroupRepo := envgrouprepo.NewEnvironmentGroupRepository(gdb)
	pipelineRepo := pipelinerepo.NewPipelineRepository(gdb)
	versionRepo := pipelinerepo.NewVersionRepository(gdb)
	stageRepo := pipelinerepo.NewStageRepository(gdb)
	taskTemplateRepo := pipelinerepo.NewTaskTemplateRepository(gdb)
	artifactRepo := artifactrepo.NewArtifactRepository(gdb)
	pipelineRunRepo := runrepo.NewPipelineRunRepository(gdb)
	taskRunRepo := runrepo.NewTaskRunRepository(gdb)
	taskRunLogRepo := runrepo.NewTaskRunLogRepository(gdb)
	dispatchJobRepo := runrepo.NewDispatchJobRepository(gdb)
	rolloutRunRepo := runrepo.NewRolloutRunRepository(gdb)
	roleRepo := permbrepo.NewRoleRepository(gdb)
	bindingRepo := permbrepo.NewBindingRepository(gdb)
	componentRoleRepo := permbrepo.NewComponentRoleRepository(gdb)
	platformRoleRepo := permbrepo.NewPlatformRoleRepository(gdb)
	platformBindRepo := permbrepo.NewPlatformRoleBindingRepository(gdb)
	searchRepo := searchrepo.NewSearchRepository(gdb)
	resourceOwnershipRepo := permbrepo.NewResourceOwnershipRepository(gdb)
	roleMappingRepo := permbrepo.NewRoleAPIMappingRepository(gdb)
	auditRepo := permbrepo.NewAuditLogRepository(gdb)
	permRequestRepo := permbrepo.NewPermissionRequestRepository(gdb)

	// Seed the built-in platform roles and bootstrap admin group binding on a
	// fresh database. Idempotent: existing roles/bindings are left untouched,
	// so this closes the "rebuilt env has zero platform grants" gap without a
	// manual SQL import. Failure is fatal — a hub with no platform grant is a
	// hub where every authenticated user lands on /forbidden.
	//
	// The grant is id-keyed: the admin client resolves the /admin group's
	// Keycloak id at seed time, so the kcAdmin client has to exist before the
	// seed runs. A realm without the /admin group fails startup here.
	kcAdmin := keycloak.NewClient(cfg.KeycloakIssuer, cfg.KeycloakAdminClientID, cfg.KeycloakAdminClientSecret)
	if err := permissionsvc.EnsureBuiltinPlatformRBAC(ctx, platformRoleRepo, platformBindRepo, kcAdmin); err != nil {
		applog.Fatalf("hub: ensure builtin platform RBAC: %v", err)
	}
	if err := permissionsvc.EnsureBuiltinPlatformViewerRole(platformRoleRepo); err != nil {
		applog.Fatalf("hub: ensure builtin platform viewer role: %v", err)
	}
	// Seed the four built-in component roles on the same boot path. Owner
	// auto-binding on component create and the owner override on every
	// authorized request both resolve "component-admin" by name; without this
	// seed a rebuilt env denies every component-scoped route (09 SQL is not
	// imported by the deployment case). Idempotent and fatal on failure, same as
	// the platform-role seed.
	if err := permissionsvc.EnsureBuiltinComponentRoles(componentRoleRepo); err != nil {
		applog.Fatalf("hub: ensure builtin component roles: %v", err)
	}

	// --- services -----------------------------------------------------------
	roleSvc := permissionsvc.NewRoleService(roleRepo)
	// roleMappingSvc is the reviewable role→action registry
	// (ACCOUNT-PERMISSION-MODEL §5.1③); it is wired into bindingSvc so the
	// mapping table is a consulted source of actions, not a decorative mirror.
	roleMappingSvc := permissionsvc.NewRoleAPIMappingService(roleMappingRepo, platformRoleRepo, componentRoleRepo)
	bindingSvc := permissionsvc.NewBindingService(bindingRepo, componentRoleRepo, platformRoleRepo, platformBindRepo, componentRepo, roleMappingSvc)
	// 服务群 / 服务管理员（shared/features/service-group.md §2.3 / §5.3）：两级
	// 授权同表，父资源管理员判定供 DomainWriteGuard 的 parent 规则族使用。
	serviceBindingRepo := permrepo.NewServiceRoleBindingRepository(gdb)
	serviceBindingSvc := permissionsvc.NewServiceBindingService(serviceBindingRepo,
		catalogrepo.NewGroupOrgResolver(serviceGroupRepo), catalogrepo.NewServiceParentResolver(catalogRepo))
	// C-10：平台级角色的定义与授予在补这两个服务之前只能靠 seed SQL 写入，
	// 没有任何主体能经 API 拿到平台级权限（ACCOUNT-PERMISSION-MODEL §10 #15）。
	platformRoleSvc := permissionsvc.NewPlatformRoleService(platformRoleRepo)
	// B-11 自定义角色（组件级）：在此之前 component_roles 只有 List，自定义角色
	// 无法经 API 建立，只能靠 seed SQL —— 组织级权限颗粒度适配不了。
	componentRoleSvc := permissionsvc.NewComponentRoleService(componentRoleRepo)
	platformBindingSvc := permissionsvc.NewPlatformBindingService(platformBindRepo, platformRoleRepo)
	resourceOwnershipSvc := permissionsvc.NewResourceOwnershipService(resourceOwnershipRepo)
	auditReporter := permissionsvc.NewAuditReporter(auditRepo)
	// permRequestSvc approves a request by writing the matching binding (with
	// expires_at). The writer routes platform vs component grants.
	permRequestSvc := permissionsvc.NewPermissionRequestService(permRequestRepo,
		permissionsvc.NewGrantWriter(bindingRepo, platformBindRepo))
	// The reaper physically removes expired grants (§7.4); authorization
	// already ignores them — this keeps the two binding tables from growing
	// without bound.
	reaper := permissionsvc.NewBindingReaper(bindingRepo, platformBindRepo)
	// Keep the reviewable role→action registry in lock-step with the role
	// definitions. Best-effort: a failure must not stop the hub booting.
	if serr := roleMappingSvc.SyncFromRoles(); serr != nil {
		applog.Warnf("hub: role→action registry sync failed (continuing): %v", serr)
	}
	// Org dimension is a hub resource: the orgs table is the source of truth
	// and the subject↔org relations live in org_members (ACCESS-CONTROL §3).
	// Keycloak is identity-only — no carrier groups, no org_admin attribute
	// sync.
	orgMemberRepo := orgrepo.NewOrgMemberRepository(gdb)
	orgSvc := orgsvc.NewOrgService(orgRepo, orgMemberRepo).WithServiceGroupCounter(serviceGroupRepo)
	// Startup orchestration (ACCESS-CONTROL §2.2): create the default org and
	// register the bootstrap admin (via its /admin group path) as its
	// administrator in org_members. Best-effort: it must not block hub startup.
	if err := orgSvc.EnsureDefaultOrgWithAdmin("admin"); err != nil {
		applog.Warnf("hub: ensure default org failed (continuing): %v", err)
	}
	// searchSvc 是跨资源的**导航**搜索：服务树页与 ⌘K 浮层共用同一个端点
	// （CONSOLE-UI-DESIGN.md 附 A N-8）。它无状态、无写路径，只做跨表查询。
	searchSvc := searchsvc.NewSearchService(searchRepo)
	// serviceGroupRepo 同时满足 catalog 侧 Create 的父资源存活性窄接口
	// GroupLookup（shared/features/service-group.md §3.1）。
	// cascadeDel 是域内级联删除器（DELETE-CONTRACT §6.4）：catalog/component
	// 两处 Delete 走它，在**同一事务**内清理子资源 —— 这是 §1.3 记的
	// 「校验与删除不在同一事务」缺口的落地（活跃运行判定仍在各 service）。
	cascadeDel := cascade.NewDeleter(gdb)
	catalogSvc := catalogsvc.NewCatalog(catalogRepo, pipelineRunRepo, serviceGroupRepo).WithCascade(cascadeDel)
	// 服务群是服务树的根（shared/features/service-group.md）：独立资源，经 org_id 归属组织。
	serviceGroupSvc := catalogsvc.NewGroupService(serviceGroupRepo, orgSvc).
		WithOrgCascade(cascadeOrgChange(gdb)).
		WithBindingCleanup(func(tx *gorm.DB, groupID uuid.UUID) error {
			return serviceBindingRepo.DeleteByResourceTx(tx, permmodels.ServiceBindingGroup, groupID)
		})
	componentSvc := componentsvc.NewComponentService(componentRepo, bindingRepo, componentRoleRepo, pipelineRunRepo).WithCascade(cascadeDel)
	// 环境级 values 文档：每环境一份，只追加版本；触发时取 overrides 作为
	// ${KEY} 替换源。chart 默认值是组件级（ComponentChartValues），由 Build
	// 任务产出版本包时抽取 values.yaml 写入，环境文档只存显式覆盖。
	chartValuesRepo := componentrepo.NewChartValuesRepository(gdb)
	envConfigSvc := componentsvc.NewEnvConfigService(envConfigRepo, chartValuesRepo)
	// 共享变量组（ui-12 §5.3 / N-26）：org 级变量组 + 组件绑定；触发时合并。
	variableGroupRepo := componentrepo.NewVariableGroupRepository(gdb)
	variableGroupSvc := componentsvc.NewVariableGroupService(variableGroupRepo)
	envSvc := envsvc.NewEnvironmentService(envRepo, envConfigRepo)
	credSvc := credsvc.NewCredentialService(credRepo)
	envGroupSvc := envgroupsvc.NewEnvironmentGroupService(envGroupRepo)
	// versionSvc 是流水线定义历史的**唯一写者**：pipelines.version 的自增与
	// pipeline_versions 的留档都在这里，别的服务只能委托它（C-09）。
	versionSvc := pipelinesvc.NewPipelineVersionService(pipelineRepo, stageRepo, taskTemplateRepo, versionRepo)
	pipelineSvc := pipelinesvc.NewPipelineService(pipelineRepo, versionSvc, pipelineRunRepo)
	// stageSvc 拿 pipelineRepo 做父存在性校验、拿 taskTemplateRepo 做软删级联
	//（DDL 的 on delete cascade 对软删不触发）；taskTemplateSvc 复用 stageSvc，
	// 因为任务模板的父链是 task → stage → pipeline（见 service/stage.go）。
	stageSvc := pipelinesvc.NewStageService(stageRepo, pipelineRepo, taskTemplateRepo)
	taskTemplateSvc := pipelinesvc.NewTaskTemplateService(taskTemplateRepo, stageSvc)
	// C-09：结构改动必须留档 —— 把版本发布钩子接到两个结构服务上，于是"建/改/删
	// 阶段或子任务"都会重新快照整份定义（体未变则去重，不产生空版本）。
	stageSvc.SetVersionPublisher(versionSvc)
	taskTemplateSvc.SetVersionPublisher(versionSvc)

	// --- artifact object storage (G5) ----------------------------------------
	// Driver comes from ARTIFACT_STORE_DRIVER; local mode requires an explicit
	// ARTIFACT_STORE_SIGN_SECRET, separate from the runner gateway token.
	// settingStore 提前到此处：filesystem 驱动的 §7 身份比对（.store-id ↔
	// platform_settings）在装配时就要读/写受限 key，后续登录模式、变更窗口、
	// BFF 会话层复用同一个实例。
	settingStore := platform.NewGormSettingStore(gdb)
	artifactWire := wireArtifactStorage(cfg, artifactIdentityDeps{db: gdb, coord: coord})
	artifactSvc := artifactsvc.NewArtifactService(artifactRepo, artifactWire.client, cfg.ArtifactStoreURLExpiry)
	wireArtifactBackground(ctx, cfg, artifactRepo, artifactWire, coordGate(coord))

	// --- 数据生命周期 GC（O-37）：审计日志 / 运行日志 / 制品版本保留与滚删 --------
	wireRetentionGC(ctx, cfg, gdb, artifactWire.deleter)

	approvalRepo := runrepo.NewPipelineApprovalRepository(gdb)
	// componentMetaResolver lets the run service denormalize org_id /
	// component_id onto hub-side PipelineApproval rows (DATA-MODEL §7.4).
	componentMeta := &componentMetaResolver{pipelineRepo: pipelineRepo, componentRepo: componentRepo}

	// Platform settings back both the change-window guard and the BFF session
	// layer; the login-mode service reads protocol mode from the same store.
	// （构造已前移到 artifact 装配段——§7 身份比对需要它，实例唯一。）
	loginMode := auth.NewSettingLoginMode(settingStore, cfg.LoginModeSeed)

	// Admin-switchable artifact object store. The chart bootstrap profile is
	// already active in artifactWire; a stored admin profile replaces it here.
	// With no encryption key the read API still works, but writes are rejected.
	objectStoreCipher, err := objectstore.NewCipher(os.Getenv("ARTIFACT_STORE_ENC_KEY"))
	if err != nil {
		applog.Warnf("hub: object store credentials cannot be saved: %v", err)
	}
	objectStoreHandler := objectstore.NewHandler(settingStore, artifactWire.client.(*artifactstorage.Switchable), objectStoreCipher)
	storedProfile, found, loadErr := objectstore.Load(settingStore)
	activeRevision := ""
	if loadErr != nil {
		applog.Warnf("hub: load object storage profile failed: %v", loadErr)
	} else if found {
		if err := objectStoreHandler.Activate(ctx, storedProfile); err != nil {
			applog.Warnf("hub: activate stored object storage profile failed: %v", err)
		} else {
			activeRevision = storedProfile.Revision
			applog.Infof("hub: artifact storage switched to stored profile=%s revision=%s", storedProfile.Profile, activeRevision)
		}
	}
	objectstore.Watch(ctx, settingStore, objectStoreHandler, 30*time.Second, activeRevision)

	// §5.2 email channel: SMTP absent => subscription endpoints still work,
	// delivery is a controlled no-op.
	notificationSvc := notification.New(approvalRepo, pipelineRunRepo)
	notificationSvc.SetReadStore(notification.NewReadStore(gdb))
	notificationSvc.SetSubscriptionStore(notification.NewGormSubscriptionStore(gdb))
	if cfg.SMTPHost != "" && cfg.SMTPFrom != "" {
		notificationSvc.SetMailer(notification.SMTPMailer{
			Host: cfg.SMTPHost, Port: cfg.SMTPPort, From: cfg.SMTPFrom,
			Username: cfg.SMTPUsername, Password: cfg.SMTPPassword,
		})
		applog.Infof("notify: email channel enabled via %s", cfg.SMTPHost)
	} else {
		notificationSvc.SetMailer(notification.NoopMailer{})
	}
	// O-36：webhook 渠道全局装配——投递与否由订阅行 webhookUrl 决定（无需
	// 全局开关；PutSubscription 已校验 http/https scheme）。
	notificationSvc.SetWebhook(notification.WebhookChannel{})

	// §2.4 第二档：Alertmanager 告警 ingestion。store/ingester 在此装配；
	// 免 JWT 端点在路由区挂 pre-auth 组（Alertmanager 无法携带用户会话）。
	alertStore := notification.NewGormAlertStore(gdb)
	notificationSvc.SetAlertStore(alertStore)
	alertIngester := notification.NewAlertIngester(alertStore, notificationSvc)

	// Business-policy assembly lives in wire.go. Every optional collaborator
	// and switch is passed at construction; nil no longer carries a meaning.
	// runner-auth.md §3：per-run token 签名密钥派生（显式 env > 制品签名密钥
	// > dev 随机 per-boot）。minter 同时服务 runSvc（铸）与 authenticator（验）。
	runTokenSecret := runtoken.DeriveSecret(cfg.RunTokenSecret, cfg.ArtifactStoreSignSecret)
	if runTokenSecret == nil {
		var err error
		if runTokenSecret, err = runtoken.RandomSecret(); err != nil {
			applog.Fatalf("hub: run token secret: %v", err)
		}
		applog.Warnf("hub: no RUN_TOKEN_SECRET / ARTIFACT_STORE_SIGN_SECRET — per-run tokens use an ephemeral per-boot key (dev only)")
	}
	runTokenMinter := runtoken.NewMinter(runTokenSecret, 0)
	runSvc, triggerSvc := wirePipelineRuntime(ctx, cfg, runServiceDeps{
		gdb:              gdb,
		runRepo:          pipelineRunRepo,
		taskRepo:         taskRunRepo,
		pipelineRepo:     pipelineSvc,
		stageRepo:        stageRepo,
		taskTemplateRepo: taskTemplateRepo,
		sweepGate:        coordGate(coord),
		dispatchRepo:     dispatchJobRepo,
		logRepo:          taskRunLogRepo,
		approvalRepo:     approvalRepo,
		approvalPolicies: approvalRepo,
		componentMeta:    componentMeta,
		rolloutStore:     rolloutRunRepo,
		approveTx:        gormApproveTxCoordinator{db: gdb},
		envMeta:          &environmentMetaResolver{envRepo: envRepo},
		production:       envRepo,
		artifacts:        artifactSvc,
		runTokenMinter:   runTokenMinter,
		vars: runVarSource{
			envConfigRepo:  envConfigRepo,
			variableGroups: variableGroupSvc,
		},
		configPinner: runVarSource{
			envConfigRepo:  envConfigRepo,
			variableGroups: variableGroupSvc,
		},
		componentGuard: componentLifecycleAdapter{componentSvc},
		notifySink:     notificationSvc.Dispatch,
		settingStore:   settingStore,
		triggerRepo:    pipelinerepo.NewTriggerRepository(gdb),
	})
	// --- in-hub executor (RUNNER-INHUB-EXECUTOR-2026-12-17 §5) --------------
	// D-S5-1: exec is the ONLY execution channel — no WS agent fallback. A
	// missing EXEC_IMAGE or in-cluster identity is a fatal misconfiguration
	// (never a silent fall-through that strands dispatch rows with no consumer).
	if cfg.ExecImage == "" {
		applog.Fatalf("hub: EXEC_IMAGE is required (exec is the only execution channel)")
	}
	// The Job template ConfigMap and the exec Role are namespaced resources
	// in the hub namespace; an empty namespace makes the driver issue
	// cluster-scoped reads that the Role never covers, so every launch fails
	// with 403 at runtime. Refuse to start instead.
	if cfg.ExecNamespace == "" {
		applog.Fatalf("hub: EXEC_NAMESPACE is required (exec Jobs, their RBAC and the job template live in one namespace)")
	}
	driver, derr := executor.NewK8sDriver(cfg.ExecNamespace)
	if derr != nil {
		applog.Fatalf("hub: in-cluster identity required for the executor: %v", derr)
	}
	execCfg := executor.Config{
		Namespace:   cfg.ExecNamespace,
		Image:       cfg.ExecImage,
		Batch:       25,
		Concurrency: cfg.ExecConcurrency,
		ExecTimeout: cfg.ExecTimeout,
		Tick:        cfg.ExecTick,
	}
	execCfg.CallbackBase = cfg.ExecCallbackBase
	if execCfg.CallbackBase == "" {
		execCfg.CallbackBase = cfg.PublicURL
	}
	execCleanup := executor.NewExecutor(dispatchJobRepo, newExecConnResolver(cfg, envRepo, credRepo, pipelineRunRepo), driver,
		func(ctx context.Context, job runmodels.DispatchJob) (string, error) {
			return runTokenMinter.Mint(job.PipelineRunID, time.Now())
		}, execCfg)
	execCleanup.SetSweepGate(coordGate(coord))
	// hub#106：并发上限改为每轮读 platform_settings（管理员可在线调，无需重启）；
	// 未设置时回退到部署期 EXEC_CONCURRENCY，升级不改变现网行为。
	execCleanup.SetCapacitySource(platform.NewExecCapacitySource(settingStore, cfg.ExecConcurrency))
	// #49：dispatch 行落 pending 时立即唤醒 executor 领取，ticker 退为兜底。
	runSvc.SetExecWake(execCleanup.Wake)
	go execCleanup.Run(ctx)
	applog.Infof("hub: in-hub executor started (namespace=%s image=%s callback=%s)", execCfg.Namespace, execCfg.Image, execCfg.CallbackBase)

	// S3: hub-owned progressive-delivery poller. The target client is
	// built from the environment's kubeconfig credential at Start time
	// (D-S3-1: user release task deploys the canary workloads; the hub
	// only observes and patches weight). Master-gated like the sweep.
	rolloutFactory := func(environmentID uuid.UUID) (rollout.TargetClient, error) {
		env, gerr := envSvc.Get(environmentID)
		if gerr != nil {
			return nil, fmt.Errorf("rollout environment %s: %w", environmentID, gerr)
		}
		if env.AccessConfig.KubeCredRef == "" {
			return nil, fmt.Errorf("rollout environment %s has no kubeconfig credential", environmentID)
		}
		credID, perr := uuid.Parse(env.AccessConfig.KubeCredRef)
		if perr != nil {
			return nil, fmt.Errorf("rollout environment %s bad kubeCredRef: %w", environmentID, perr)
		}
		cred, cerr := credSvc.Get(credID)
		if cerr != nil || cred.Value == "" {
			return nil, fmt.Errorf("rollout environment %s credential: %v", environmentID, cerr)
		}
		return rollout.NewKubeTargetClient([]byte(cred.Value))
	}
	rolloutCoord := runsvc.NewRolloutCoordinator(rolloutFactory, rolloutRunRepo,
		runSvc.FinishRolloutTask, 5*time.Second, coordGate(coord))
	// hub#119: the poller discovers candidates from the database on every
	// master tick instead of being started by the status callback. The
	// candidate source is the run service itself (set after construction,
	// same cycle as SetRolloutDriver).
	rolloutCoord.SetCandidateSource(runSvc.ListRolloutCandidates)
	runSvc.SetRolloutDriver(rolloutCoord)
	// hub#119/hub#120c: Controllers live only on the master. A standby that
	// receives rollout control forwards it to the master over the pod network;
	// when coordination is off there is no master to forward to and
	// ControlRollout still gates on sweepGate (nil = always master).
	if coord != nil {
		runSvc.SetMasterHint(coord.MasterHint)
		// hub#120a: identify this replica in rollout_runs.owner_pod_ip so the
		// poller's claim-before-register check can reject a stale master that
		// resumes inside the lease-TTL window.
		rolloutCoord.SetOwner(coordination.ResolvePodIP(), coord.ActivePodIPs)
		// hub#120c: a standby forwards rollout control to the master over the
		// pod network. The browser can only reach a load-balanced Service and
		// cannot address the master's PodIP, so the 409 hint is kept only as
		// the fallback when the forwarder cannot be built.
		if cfg.TLSCertFile != "" {
			if caFile := hubCAFile(cfg.TLSCertFile); caFile != "" {
				if fwd, ferr := newPodRolloutForwarder(caFile, hubPort(cfg.Addr)); ferr != nil {
					applog.Warnf("hub: rollout forwarder disabled (%v); standby will answer 409 + master hint", ferr)
				} else {
					runSvc.SetRolloutForwarder(fwd)
				}
			}
		}
	}
	go rolloutCoord.Run(ctx)
	applog.Infof("hub: rollout poller started (master-gated, discovery on each tick)")
	// runner-auth.md §4 (#29-D)：签发端点仅装配 run 作用域校验面（窄接口
	// 适配器，DeclaredKeysForRun 对齐 RunKeyScope）。全局声明集桥已移除，
	// 无 run 身份的签发一律 403；artifact 域不 import run 栈。
	artifactSvc.SetKeyScope(runKeyScopeAdapter{runSvc})
	// D-S5-1: status / log reflux now arrives exclusively through the HTTPS
	// exec-callback endpoint (executor.ExecCallbackPath), wired below. The WS
	// gateway status / log / claim / connect handlers are retired.

	// Background reaper physically deletes expired role bindings (§7.4).
	go reaper.Run(ctx, cfg.BindingReapInterval)

	approvalCenterHandler := runhandler.NewApprovalCenterHandler(runSvc)
	// pending 视图的未指派池按 approval:approve 收窄（checker 供 handler 内
	// 逐请求判定，权限模型与 wrap() 同源）。该动作是组件级，须逐行按
	// componentId 判定，平台级检查只作补充。
	approvalCenterHandler.SetPermissionChecker(bindingSvc)
	approvalCenterHandler.SetComponentPermissionChecker(bindingSvc)

	// --- handlers -----------------------------------------------------------
	orgHandler := orghandler.NewOrgHandler(orgSvc)
	catalogHandler := cataloghandler.NewCatalogHandler(catalogSvc)
	serviceGroupHandler := cataloghandler.NewServiceGroupHandler(serviceGroupSvc, catalogSvc, orgSvc.NamesByIDs)
	componentHandler := componenthandler.NewComponentHandler(componentSvc, catalogrepo.NewServiceParentResolver(catalogRepo))
	// §6.1 依赖图（服务树治理）：声明/解除/双向列表，环在写入时拒绝。
	dependencySvc := componentsvc.NewDependencyService(componentrepo.NewDependencyRepository(gdb), componentSvc)
	envConfigHandler := componenthandler.NewEnvConfigHandler(envConfigSvc)
	variableGroupHandler := componenthandler.NewVariableGroupHandler(variableGroupSvc, serviceBindingSvc, bindingSvc, orgAdminIDsOf(orgRepo))
	envHandler := envhandler.NewEnvironmentHandler(envSvc)
	credHandler := credhandler.NewCredentialHandler(credSvc)
	envGroupHandler := envgrouphandler.NewEnvironmentGroupHandler(envGroupSvc)
	pipelineHandler := pipelinehandler.NewPipelineHandler(pipelineSvc)
	stageHandler := pipelinehandler.NewStageHandler(stageSvc)
	taskTemplateHandler := pipelinehandler.NewTaskTemplateHandler(taskTemplateSvc)
	pipelineVersionHandler := pipelinehandler.NewPipelineVersionHandler(versionSvc)
	triggerHandler := pipelinehandler.NewTriggerHandler(triggerSvc)
	artifactHandler := artifacthandler.NewArtifactHandler(artifactSvc,
		&runArtifactSource{runs: pipelineRunRepo, pipes: pipelineRepo}, cfg.ArtifactStoreMaxSize)
	roleHandler := permhandler.NewRoleHandler(roleSvc)
	componentRoleHandler := permhandler.NewComponentRoleHandler(componentRoleSvc)
	resourceOwnershipHandler := permhandler.NewResourceOwnershipHandler(resourceOwnershipSvc)
	roleMappingHandler := permhandler.NewRoleAPIMappingHandler(roleMappingSvc, roleMappingRepo)
	permRequestHandler := permhandler.NewPermissionRequestHandler(permRequestSvc)
	userInfoHandler := permhandler.NewUserInfoHandler(platformBindRepo, platformRoleRepo)
	pipelineRunHandler := runhandler.NewPipelineRunHandler(runSvc)
	searchHandler := searchhandler.NewSearchHandler(searchSvc)
	releaseSvc := runsvc.NewReleaseService(rolloutRunRepo)
	releaseHandler := runhandler.NewReleaseHandler(releaseSvc)
	pkgVerHandler := packageversion.NewHandler(cfg)

	// --- auth (unconditionally wired; fail-closed) --------------------------
	// config.Validate guarantees KEYCLOAK_ISSUER is set, so the OIDC
	// middleware and the PAT verification chain are always active.
	auth, err := middleware.NewAuthenticator(ctx, middleware.AuthConfig{
		IssuerURL: cfg.KeycloakIssuer,
		ClientID:  cfg.KeycloakResourceClientID,
	})
	if err != nil {
		applog.Fatalf("hub: failed to init authenticator: %v", err)
	}
	// §6.4 PAT：令牌管理端点走 scoped 组（与全部管理面同口径）；PAT bearer
	// （sdp_pat_ 前缀）→ 哈希查表，以属主身份放行。
	patSvc := permissionsvc.NewPATService(permbrepo.NewPATRepository(gdb))
	auth.SetPATVerifier(func(rawToken string) (string, string, error) {
		row, verr := patSvc.Verify(rawToken)
		if verr != nil {
			return "", "", verr
		}
		// scope 回传进 claims，由 RequirePATWriteScope 消费（§6.4）：read 令牌
		// 在方法门被拦下所有非安全方法，不再以属主身份放行全部写操作。
		return row.Subject, row.Scopes, nil
	})
	// runner-auth.md §3：per-run 机器 token 校验链（HMAC 自签，前缀路由）。
	// 端点级授权（key ∈ run 声明集）在签发 handler 里做；作用域面（run token
	// 只能打制品机器端点）由 api 组上的 RunTokenScopeGuard 承担。
	auth.SetRunTokenVerifier(func(rawToken string) (*middleware.RunTokenIdentity, error) {
		claims, verr := runTokenMinter.Verify(rawToken, time.Now())
		if verr != nil {
			return nil, verr
		}
		return &middleware.RunTokenIdentity{RunID: claims.RunID, JTI: claims.JTI, ExpiresAt: claims.ExpiresAt}, nil
	})

	// --- router -------------------------------------------------------------
	// (Org carrier-group reconcile removed: the org dimension lives in the
	// hub org_members relation table, not in Keycloak groups.)

	r := gin.Default()

	// 协调框架内部上报端点（§4.4）：pod 间直连，仅 master 可收（先自证，
	// 非 master 409 指路）。外部网关只路由 /api 与 gateway 路径，/internal
	// 不经公网——网络边界即安全边界。
	if coord != nil {
		coordination.NewReportHandler(coord).RegisterRoutes(r)
		// hub#120c: rollout control forwarded from a standby lands here on the
		// master. Same pod-network-only boundary as the report endpoint.
		(&rolloutControlHandler{svc: runSvc, gate: coordGate(coord), hintFn: coord.MasterHint}).RegisterRoutes(r)
	}

	// B-09: Hub-side metrics surface. The Runner already serves /metrics via
	// controller-runtime's built-in server; this gives the Hub the same
	// scrape target (hand-rolled Prometheus text, no extra dependency) so a
	// single scrape job covers both control-plane and runner. The middleware
	// records per-request counters and latency; /metrics exposes them.
	r.Use(metrics.GinMiddleware())
	metrics.SetBuildInfo(buildVersion, buildDate, runtime.Version())
	r.GET("/metrics", metrics.GinHandler())

	// Kubernetes probe endpoints (see internal/health package doc):
	// /healthz = liveness (process only), /readyz = readiness (DB ping,
	// 503 when unreachable so the gateway backend pool drops this replica).
	// Unauthenticated and outside swagger, same stance as /metrics.
	r.GET("/healthz", health.Live)
	r.GET("/readyz", health.Ready(gdb))

	// 防御纵深标准件（O-34/O-35）：全站安全响应头。挂根引擎，覆盖 API、网关与
	// /metrics 全部路径；纯注入、零状态、不挡请求。
	r.Use(middleware.SecurityHeaders())

	// --- BFF session layer (AUTH-ARCHITECTURE.md) -------------------------
	// Pre-auth endpoints (/api/v1/auth/*) + session-cookie verification path;
	// wiring lives in auth_setup.go.
	_ = setupBFFAuth(r, gdb, auth, kcAdmin, cfg.KeycloakIssuer, cfg.KeycloakClientID, cfg.KeycloakRedirectURI, loginMode, auditReporter)

	// Group bindings are id-keyed at creation (B4 根治): both binding services
	// resolve the KC group id through the admin client when a group grant is
	// written, so there is no path-keyed window for a same-name group
	// recreation to inherit. Group deletion is handled by the event poller
	// below and the hub-side cascade.
	bindingSvc.SetGroupIDResolver(kcAdmin)
	serviceBindingSvc.SetGroupIDResolver(kcAdmin)
	platformBindingSvc.SetGroupIDResolver(kcAdmin)
	// Owner auto-bind (§7.4) writes a component-role binding directly through
	// the repository, bypassing BindingService.Create — so it needs the same
	// resolver or group owners would land as path-keyed rows that ListMatching
	// never joins (hub#111).
	componentSvc.WithGroupResolver(kcAdmin)

	// B3：KC 组变更事件轮询——成员变更把该用户会话标 stale（下次请求即
	// 重解析），组删除（含 KC 控制台直删）按 id 清绑定，杜绝同名重建复活。
	poller := session.NewGroupEventPoller(session.NewRepository(gdb),
		func(ctx context.Context) ([]keycloak.AdminEvent, error) {
			return kcAdmin.ListAdminEvents(ctx, 0, 200)
		},
		[]session.GroupDeletedCleaner{bindingRepo, platformBindRepo},
		30*time.Second,
	)
	go poller.Run(context.Background())

	api := r.Group("/api/v1")

	api.Use(auth.Middleware())
	// §6.4 PAT scope 方法门：scope=read 的 PAT 令牌拦截全部非安全方法。
	// 必须挂在 auth 之后（吃 claims 里的 PATScope）；JWT/会话身份无此字段直接放行。
	api.Use(middleware.RequirePATWriteScope())
	// UserContext runs after auth and lifts the token's identity dimensions
	// (subject / display name / groups / orgs) into the request context. The
	// org dimension resolves from the hub-side org_members relation table
	// (ACCESS-CONTROL §3): the token `sub` + group paths are the lookup keys,
	// the same ids bindings and membership rows key on. Token-groups parsing
	// remains only as the resolver-error fallback.
	api.Use(middleware.UserContextWithOrgs(orgMembershipSource(orgMemberRepo)))
	// runner-auth.md §3：per-run token 作用域面护栏——run 身份只能打制品
	// 机器端点，其余路径一律 401（scope 泄漏即拒绝）。
	api.Use(middleware.RunTokenScopeGuard(map[string]struct{}{
		"/api/v1/artifacts/upload-url":   {},
		"/api/v1/artifacts/storage-url":  {},
		"/api/v1/runs/:id/exec-callback": {},
		"/api/v1/runs/:id/chart-values":  {},
	}))
	// AuditMiddleware is the single cross-cutting writer for mutating requests
	// (§6). It runs after UserContext so the subject is resolved, and wraps
	// every route so business code never writes audit rows itself. The
	// locator denormalizes the owning component onto each row (ui-12 5.4
	// 组件级审计下沉) — components are their own owner, pipelines/runs resolve
	// through the same ComponentLocator the RBAC guards use.
	api.Use(middleware.AuditMiddleware(auditReporter, permissionsvc.NewComponentLocator(pipelineRepo, pipelineRunRepo)))

	domainLocator := permissionsvc.NewComponentLocator(pipelineRepo, pipelineRunRepo)
	xr := permissionsvc.NewExtendedLocator(domainLocator, stageRepo, taskTemplateRepo, artifactRepo, envRepo, variableGroupRepo)
	// 规则表（哪些裸写已关的唯一真源）与守卫组路由表在 guard_tables.go；未列出的写路由
	// 放行（fail-open），runner 机器流端点在 middleware.RunnerFlowWhitelist 里显式留观。
	api.Use(middleware.DomainWriteGuard(bindingSvc, bindingSvc, domainLocator, xr, resourceOwnershipSvc, orgRepo, domainRules(), serviceBindingSvc))

	// 认证接口限流（O-34）：单副本 in-memory 令牌桶，按客户端 IP 限速，防暴破。
	// 多副本下不跨副本共享计数（已在 ratelimit.go 注记），需全局限流时前置 redis。
	// HUB_RATE_LIMIT_RPS=0（默认）即关闭。
	if cfg.RateLimitRPS > 0 {
		rl := middleware.NewRateLimit(cfg.RateLimitRPS, cfg.RateLimitBurst)
		go rl.StartSweeper(10 * time.Minute)
		api.Use(rl.Handler())
	}
	// CORS（O-34）：默认空白名单 = 不处理（同源场景）。仅当显式配置
	// HUB_CORS_ORIGINS 时才回显 Access-Control-*，避免误开通任意域。
	if len(cfg.CORSOrigins) > 0 {
		api.Use(middleware.CORS(cfg.CORSOrigins))
	}

	// Org / target / catalog / component management — no component-scoped
	// permission check in this M1 wiring.
	orgScope := middleware.ResolveOrgScope(bindingSvc, permmodels.ActionUserManage, orgRepo)
	orgHandler.RegisterRoutes(api, orgScope)
	catalogHandler.RegisterRoutes(api, orgScope)
	serviceGroupHandler.RegisterRoutes(api, orgScope)
	componentHandler.RegisterRoutes(api, orgScope)
	variableGroupHandler.RegisterRoutes(api)
	envHandler.RegisterRoutes(api)
	credHandler.RegisterRoutes(api)
	envGroupHandler.RegisterRoutes(api)
	pipelineHandler.RegisterRoutes(api)
	stageHandler.RegisterRoutes(api)
	taskTemplateHandler.RegisterRoutes(api)
	pipelineVersionHandler.RegisterRoutes(api)
	artifactHandler.RegisterRoutes(api)
	// In-hub executor 回灌端点（RUNNER-INHUB §8）：per-run token 自守
	// （RunTokenScopeGuard 允许清单 + handler 内 runID 复核与身份覆写），
	// RunnerFlowWhitelist 留观豁免用户 RBAC。
	execCallback := executor.NewCallbackHandler(runSvc, func(ctx context.Context, runID uuid.UUID) error {
		return execCleanup.CleanupByRun(ctx, dispatchJobRepo, runID)
	})
	// HUB-CONTROL-PLANE: each runner segment reports done separately so the
	// hub retires exactly one dispatch row and re-enters the orchestrator
	// without treating the whole run as terminal.
	execCallback.SetSegmentDoneHook(func(ctx context.Context, _ uuid.UUID, dispatchJobID uuid.UUID) (bool, error) {
		won, err := execCleanup.CompleteSegment(ctx, dispatchJobRepo, dispatchJobID)
		// Retiring a segment frees one concurrency slot (hub#104). Poke the
		// claim loop so a row that was left pending at capacity is launched
		// now instead of waiting for the next tick.
		if err == nil {
			execCleanup.Wake()
		}
		return won, err
	})
	api.POST(strings.TrimPrefix(executor.ExecCallbackPath, "/api/v1"), execCallback.Handle)
	// chart-values：Build 任务容器用 run token 回传版本包 values.yaml（组件级
	// 默认值，component 从 run 反查）。与 exec-callback 同一条 run token 链。
	chartValuesHandler := executor.NewChartValuesHandler(domainLocator, envConfigSvc)
	api.PUT(strings.TrimPrefix(executor.ChartValuesPath, "/api/v1"), chartValuesHandler.Handle)
	releaseHandler.RegisterRoutes(api)
	roleHandler.RegisterRoutes(api)
	componentRoleHandler.RegisterRoutes(api)
	// C-10 平台级 RBAC 端点 + §3 / §5.1③ / §6 / §7.2 的四张表端点。
	// §11 步骤 4 收口：平台级路由要求持有平台级 user:manage
	// 动作（种子里 `/admin` 组 → admin 角色即含该动作）。
	platformGroup := api.Group("/")
	platformGroup.Use(middleware.RequirePlatformPermission(bindingSvc, permmodels.ActionUserManage))
	// §7 组件级角色绑定是权限写入口：读与写都收平台组（iam:user:manage）。
	// 绑定表是授权来源本身——任何登录用户可自绑 component-admin 的窗口必须关死，
	// 与自定义角色的「读裸 api / 写平台组」不同（B-11 先例只放行读，因为角色
	// 定义不是按组件的授权关系）。GrantedBy 由 handler 从认证主体落。
	bindingHandler := permhandler.NewBindingHandler(bindingSvc, componentRepo)
	serviceRoleBindingHandler := permhandler.NewServiceRoleBindingHandler(serviceBindingSvc, bindingSvc, orgAdminIDsOf(orgRepo))
	serviceRoleBindingHandler.RegisterRoutes(api)
	bindingHandler.RegisterRoutes(platformGroup)
	permhandler.NewPlatformRoleHandler(platformRoleSvc).RegisterRoutes(platformGroup)
	permhandler.NewPlatformRoleBindingHandler(platformBindingSvc).RegisterRoutes(platformGroup)
	// 动作词汇表是角色表单的候选集真源（console#6）。只读、无敏感信息，挂在认证层而非
	// 平台组：能建角色的人一定能读到词汇表，反向（能读词汇表）不等于能建角色。
	permhandler.NewActionVocabularyHandler().RegisterRoutes(api)
	// §5.1 变更窗口 / §6.3 平台设置（平台级 KV）：读挂在平台组同权限；
	// 变更窗口的**执行**在 runSvc 触发闸门（装配于 wire.go）。
	platformSettingStore := settingStore // reuse the login-mode setting store
	platformHandler := platform.NewHandler(platformSettingStore)
	platformHandler.SetExecCapacityFallback(cfg.ExecConcurrency)
	platformGroup.GET("/platform/settings/change-window", platformHandler.GetChangeWindow)
	platformGroup.PUT("/platform/settings/change-window", platformHandler.PutChangeWindow)
	platformGroup.GET("/platform/settings/exec-capacity", platformHandler.GetExecCapacity)
	platformGroup.PUT("/platform/settings/exec-capacity", platformHandler.PutExecCapacity)
	platformGroup.GET("/platform/settings/object-storage", objectStoreHandler.Get)
	platformGroup.PUT("/platform/settings/object-storage", objectStoreHandler.Put)
	platformGroup.POST("/platform/settings/object-storage/test", objectStoreHandler.Test)
	// 组织删除是高危平台级动作（service 层不做权限校验，鉴权在路由层）：
	// 读/建/改仍挂裸 api，仅 DELETE 收到本组，开鉴权后要求平台级 user:manage。
	orgHandler.RegisterAdminRoutes(platformGroup)
	// 组织归属关系（ACCESS-CONTROL §3）：主体（user sub / 组路径）↔ 组织的
	// 显式绑定。挂平台组（user:manage）——归属是管理面动作；资源创建端点
	// 不携带组织，前端选定组织后经这组端点落库。
	orghandler.NewOrgMemberHandler(orgsvc.NewOrgMemberService(orgMemberRepo, orgRepo)).
		RegisterRoutes(platformGroup)
	// B-11 自定义角色：组件级角色的**读**在上面的裸 api（console 角色选择器要用），
	// **写**与平台级角色同组 —— 角色定义是权限来源，必须过平台级 user:manage。
	componentRoleHandler.RegisterAdminRoutes(platformGroup)
	resourceOwnershipHandler.RegisterRoutes(platformGroup)
	roleMappingHandler.RegisterRoutes(platformGroup)
	permRequestHandler.RegisterRoutes(platformGroup)
	// 目录代理（D3 重估后的管理面，ui-05 §7.14 M1 / ui-09 N-34）：console 的
	// 用户/组目录选择器与账号管理经 hub 代理 Keycloak Admin REST，前端不持
	// Admin 凭据。挂本组（user:manage）；存量 legacy /org: 前缀组对代理只读
	// （handler 侧强制）。
	// 目录代理的删号端点（/keycloak/users/:id、/keycloak/groups/:id）须先
	// 级联清 hub 绑定与活动会话，否则删除后残留 grant 仍可授权（坑2）。
	// session.Repository 是 *gorm.DB 的无状态薄包装，这里用同一 gdb 建实例；
	// setupBFFAuth 里那个实例在其函数作用域内，取不到。
	permhandler.NewKeycloakDirectoryHandler(kcAdmin).
		WithCascade(platformBindRepo, bindingRepo, session.NewRepository(gdb), orgMemberRepo).
		RegisterRoutes(platformGroup)
	// realmsettings 管理面（AUTH-ARCHITECTURE §5）：login 模式切换 + IDP CRUD。
	realmsettings.NewHandler(kcAdmin, loginMode).RegisterRoutes(platformGroup)
	// ACCESS-CONTROL §7 / §8 — K8s RBAC 授权层：集群权限 CRUD + kubeconfig
	// 签发（CSR）+ 吊销（换 subject）。复用环境凭据直连目标集群，hub 不持 CA。
	// 挂平台组（user:manage）：集群权限是高危平台级动作。
	k8srbacRepo := k8srbac.NewRepository(gdb)
	k8srbacResolver := &kubeconfigResolver{envSvc: envSvc, credSvc: credSvc}
	k8srbacSvc := k8srbac.NewService(k8srbacRepo, k8srbacResolver)
	k8srbac.NewClusterPermissionHandler(k8srbacSvc).RegisterRoutes(platformGroup)

	// 协调框架 drain（§4.6）：高危平台级动作，与集群权限同组（user:manage）。
	if coord != nil {
		coordination.NewAdminHandler(coord).RegisterRoutes(platformGroup)
	}
	// STATUS #19 + ui-12 5.4 组件级审计下沉：审计读端点
	// 双通道 —— 平台管理员（user:manage）全量可查；组件管理员（component:
	// manage）须携带 ?componentId= 且查询被 handler 强制钳到该组件。
	// RequireAuditAccess 中间件 + handler 过滤双保险；写入仍由
	// AuditMiddleware 独占。
	auditGroup := api.Group("/")
	auditGroup.Use(middleware.RequireAuditAccess(bindingSvc, bindingSvc))
	permhandler.NewAuditLogHandler(auditRepo).RegisterRoutes(auditGroup)
	userInfoHandler.RegisterRoutes(api)
	searchHandler.RegisterRoutes(api)
	// §9.10 版本矩阵（CM package-versions → env → 只读端点）。
	pkgVerHandler.RegisterRoutes(api)

	// Component-scoped routes get a RequirePermission wrapper. The locator
	// resolves the pipeline/run ids some of these routes carry to the
	// component that owns them, so the binding check runs against the right
	// component instead of looking a pipeline id up as if it were a component
	// id (ACCOUNT-PERMISSION-MODEL §10 #14).
	// 组件作用域路由挂两层守卫。§4 的鉴权链是
	// 两段固定顺序，短路语义一致：
	//   a 段 资源归属（吃 token 的 `/org:<slug>`，查 resource_ownership）
	//   b 段 RBAC 决策（吃 hub 绑定表，按 token `sub`/组查绑定）
	// 两段都先经 permLocator 把路径 id 解析到**拥有它的组件**，所以流水线 /
	// 运行继承其组件的归属 —— 归属只需登记一次，不必每个 pipeline 一行。
	permLocator := permissionsvc.NewComponentLocator(pipelineRepo, pipelineRunRepo)
	wrap := func(res middleware.Resource, param, perm string, h gin.HandlerFunc) []gin.HandlerFunc {
		req := middleware.Requirement{Resource: res, Param: param, Permission: perm}
		return []gin.HandlerFunc{
			middleware.RequireResourceOwnership(resourceOwnershipSvc, orgRepo, permLocator, req),
			middleware.RequirePermission(bindingSvc, permLocator, req),
			h,
		}
	}
	// 通知中心（STATUS §2 #7）：铃铛流 read-mark 游标由服务端时钟维护。
	notificationHandler := notification.NewHandler(notificationSvc)
	scoped := api.Group("/")
	scoped.GET("/notifications", notificationHandler.List)
	// 通知 SSE（PERFORMANCE-100X P-1）：回放 + 变化推送，无终态常驻；轮询端点保留兜底。
	scoped.GET("/notifications/stream", notificationHandler.Stream)
	scoped.POST("/notifications/read-mark", notificationHandler.ReadMark)
	scoped.GET("/notifications/subscription", notificationHandler.GetSubscription)
	scoped.PUT("/notifications/subscription", notificationHandler.PutSubscription)

	// §2.4 第二档：Alertmanager 告警 ingestion 端点。免 JWT（挂根引擎 pre-auth
	// 组，先例 = /api/v1/auth）。#6 收口 fail-closed：共享 token 门
	// （HUB_ALERT_WEBHOOK_TOKEN）未配置 = 路由不挂载——免 JWT 端点不带门不允许
	// 存在；未配置告警推送的部署零损失，配置的部署必然两端一起设（chart 侧
	// alertIngest.enabled=true 时 token/tokenRef 模板期 required）。
	if cfg.AlertWebhookToken == "" {
		applog.Warnf("notify: HUB_ALERT_WEBHOOK_TOKEN 未配置——/api/v1/alerts/webhook 不挂载（fail-closed：免 JWT 端点必须带共享 token 门）")
	} else {
		notification.NewAlertWebhookHandler(alertIngester, cfg.AlertWebhookToken).
			RegisterRoutes(r.Group("/api/v1"))
		applog.Infof("notify: alert ingestion endpoint enabled with shared token gate")
	}
	// §6.4 个人访问令牌：任何登录用户管理自己的令牌（无净新增权限动作）。
	patHandler := permhandler.NewPATHandler(patSvc)
	scoped.GET("/me/tokens", patHandler.List)
	scoped.POST("/me/tokens", patHandler.Create)
	scoped.DELETE("/me/tokens/:id", patHandler.Revoke)
	// 个人信息：已认证用户改自己的姓名 / 邮箱，由 hub 代理写回 Keycloak（身份真源，
	// hub 不存用户表）。主体 = token sub；与 /me/tokens 同属「用户自态」，无净新增权限动作。
	profileHandler := permhandler.NewProfileHandler(permissionsvc.NewProfileService(kcAdmin))
	scoped.PUT("/me/profile", profileHandler.Update)
	scoped.POST("/pipelines/:id/runs", wrap(middleware.ResourcePipeline, "id", permmodels.ActionPipelineTrigger, pipelineRunHandler.Trigger)...)
	scoped.GET("/pipelines/:id/runs", wrap(middleware.ResourcePipeline, "id", permmodels.ActionComponentRead, pipelineRunHandler.ListByPipeline)...)
	// 全局运行列表（运行中心）：跨 pipeline 巡视，支持 ?phase= 过滤。
	// 组织可见域（#2 收口）：普通用户只看本人所属组织的运行（orgIDs 由
	// ResolveOrgScope 注入 ctx，service ListAll 落 org_id IN 过滤）；平台
	// 管理员（iam:user:manage，/admin L1 同款）全量可查。
	scoped.GET("/runs", middleware.ResolveOrgScope(bindingSvc, permmodels.ActionUserManage, orgRepo), pipelineRunHandler.ListAll)
	// 运行中心「组件」下拉：与 /runs 同一可见域、同一筛选参数，返回去重组件集。
	// 静态段须先于 /runs/:id 注册。
	scoped.GET("/runs/facets", middleware.ResolveOrgScope(bindingSvc, permmodels.ActionUserManage, orgRepo), pipelineRunHandler.Facets)
	// 灰度快照列表与 /runs 同一可见域：ResolveOrgScope 先注入 orgIDs（admin 为全量）。
	// 不挂时 handler 读不到 scope 会 fail-closed 返回空集——admin 也看不到任何灰度行，
	// 发布页的「暂停」按钮因此永远禁用（OP-38 端到端暴露）。
	releaseHandler.RegisterListRoute(scoped, middleware.ResolveOrgScope(bindingSvc, permmodels.ActionUserManage, orgRepo))
	// 详情/日志/进度类读端点（#2 收口）：与 /pipelines/:id/runs 的 GET 门同一
	// 语义 —— run 经 permLocator 解析到拥有它的组件，走 §4 两段链
	// （resource_ownership 归属 + component:component:read）。
	scoped.GET("/runs/:id", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.Get)...)
	scoped.GET("/runs/:id/tasks", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.ListTasks)...)
	scoped.GET("/runs/:id/progress", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.Progress)...)
	// DATA-MODEL §6.5 确认新增：阶段级进度卡（derive-on-read 聚合）。
	scoped.GET("/runs/:id/stage-progress", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.StageProgress)...)
	scoped.GET("/runs/:id/log", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.GetLogs)...)
	// 运行级日志 SSE（ui-12 §5.5 / N-27）：回放历史 + 轮询增量，run 终态关闭。
	scoped.GET("/runs/:id/log/stream", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.StreamLogs)...)
	// 进度 SSE（PERFORMANCE-100X P-1）：回放当前快照 + 变化推送，终态关闭；
	// 轮询端点 /runs/:id/progress 保留为降级兜底。
	scoped.GET("/runs/:id/progress/stream", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.StreamProgress)...)
	scoped.GET("/runs/:id/tasks/:name/log", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.GetLogs)...)
	scoped.POST("/pipelines/:id/runs/:runId/tasks/:taskName/decision", wrap(middleware.ResourcePipeline, "id", permmodels.ActionApprovalApprove, pipelineRunHandler.Approve)...)
	scoped.POST("/runs/:id/tasks/:name/rollout", wrap(middleware.ResourceRun, "id", permmodels.ActionPipelineTrigger, pipelineRunHandler.ControlRollout)...)
	// 重派发：把卡在 Pending 的 run 重新投递给当前在线的 runner。
	scoped.POST("/runs/:id/redispatch", wrap(middleware.ResourceRun, "id", permmodels.ActionPipelineTrigger, pipelineRunHandler.Redispatch)...)
	// 取消运行：停掉 Pending/Running/WaitingApproval 的 run（Runner 置 Cancelled
	// 并清在途 TaskRun）；终态 run 返回 409（service 侧 ErrRunTerminal）。
	scoped.POST("/runs/:id/cancel", wrap(middleware.ResourceRun, "id", permmodels.ActionPipelineTrigger, pipelineRunHandler.Cancel)...)
	// 单任务重跑：只重跑某个任务及其下游，不重投整个 run（C-07）。
	scoped.POST("/runs/:id/tasks/:name/rerun", wrap(middleware.ResourceRun, "id", permmodels.ActionPipelineTrigger, pipelineRunHandler.RerunTask)...)
	// 任务执行历史：每次 rerun 归档一代只读快照（#30）。
	scoped.GET("/runs/:id/tasks/:name/attempts", wrap(middleware.ResourceRun, "id", permmodels.ActionComponentRead, pipelineRunHandler.TaskAttempts)...)

	// 触发器（ui-12 §4.3 / N-21）：全部 pipeline 作用域，权限经组件归属解析。
	// cron-preview 挂 triggers 的静态兄弟段（/pipelines/:id/triggers-preview），
	// 避开与 :triggerId 的通配冲突。
	scoped.POST("/pipelines/:id/triggers", wrap(middleware.ResourcePipeline, "id", permmodels.ActionPipelineUpdate, triggerHandler.Create)...)
	scoped.GET("/pipelines/:id/triggers", wrap(middleware.ResourcePipeline, "id", permmodels.ActionPipelineRead, triggerHandler.List)...)
	scoped.POST("/pipelines/:id/triggers-preview", wrap(middleware.ResourcePipeline, "id", permmodels.ActionPipelineRead, triggerHandler.CronPreview)...)
	scoped.PUT("/pipelines/:id/triggers/:triggerId", wrap(middleware.ResourcePipeline, "id", permmodels.ActionPipelineUpdate, triggerHandler.Update)...)
	scoped.DELETE("/pipelines/:id/triggers/:triggerId", wrap(middleware.ResourcePipeline, "id", permmodels.ActionPipelineUpdate, triggerHandler.Delete)...)
	scoped.POST("/pipelines/:id/triggers/:triggerId/rotate", wrap(middleware.ResourcePipeline, "id", permmodels.ActionPipelineUpdate, triggerHandler.Rotate)...)

	// 审批中心（ui-12 §5.1）：三视图按登录主体过滤，无需资源定位。
	scoped.GET("/approvals", approvalCenterHandler.List)
	// 审批策略：读 pipeline:read、写 component:manage（决策 #4 权限矩阵）。
	scoped.GET("/components/:id/approval-policies", wrap(middleware.ResourceComponent, "id", permmodels.ActionComponentRead, approvalCenterHandler.ListPolicies)...)
	scoped.PUT("/components/:id/approval-policies", wrap(middleware.ResourceComponent, "id", permmodels.ActionComponentManage, approvalCenterHandler.UpsertPolicy)...)
	// §6.1 依赖图：声明 / 解除（写）与双向列表（读）。
	dependencyHandler := componenthandler.NewDependencyHandler(dependencySvc)
	scoped.POST("/components/:id/dependencies", wrap(middleware.ResourceComponent, "id", permmodels.ActionComponentManage, dependencyHandler.Add)...)
	scoped.DELETE("/components/:id/dependencies", wrap(middleware.ResourceComponent, "id", permmodels.ActionComponentManage, dependencyHandler.Remove)...)
	scoped.GET("/components/:id/dependencies", wrap(middleware.ResourceComponent, "id", permmodels.ActionComponentRead, dependencyHandler.List)...)
	// PLANS #30：组件粒度 UI 降级的唯一真源（自报告，UX 用途非安全边界）——
	// 与强制点走同一 ResolveComponentActions，UI 降级与服务端 403 永不背离。
	capabilitiesHandler := permhandler.NewCapabilitiesHandler(bindingSvc)
	scoped.GET("/components/:id/capabilities", wrap(middleware.ResourceComponent, "id", permmodels.ActionComponentRead, capabilitiesHandler.Get)...)
	scoped.GET("/components/:id/service-group", wrap(middleware.ResourceComponent, "id", permmodels.ActionComponentRead, componentHandler.ServiceGroupOf)...)

	// Config / config-version / variable-group-binding 的组件作用域端点必须
	// 挂权限门（2026-12-09 云上 E2E 审计发现：裸挂 api 组时未绑定用户可写
	// 组件配置——capabilities/dependencies 同构早已收口）。读=config:read、
	// 写=config:update。组织级 variable-groups CRUD 与按绑定 id 的 Unbind
	// （路由参数是绑定 id 非 :id 组件，无法用 ResourceComponent 包装）仍走
	// 各 handler 的 RegisterRoutes —— 跟进条目见 pytest 仓设计文档。
	scoped.GET("/components/:id/env-configs/:envId", wrap(middleware.ResourceComponent, "id", permmodels.ActionConfigRead, envConfigHandler.Get)...)
	scoped.PUT("/components/:id/env-configs/:envId", wrap(middleware.ResourceComponent, "id", permmodels.ActionConfigUpdate, envConfigHandler.Save)...)
	scoped.GET("/components/:id/env-configs/:envId/versions", wrap(middleware.ResourceComponent, "id", permmodels.ActionConfigRead, envConfigHandler.ListVersions)...)
	scoped.GET("/components/:id/env-configs/:envId/versions/:version", wrap(middleware.ResourceComponent, "id", permmodels.ActionConfigRead, envConfigHandler.GetVersion)...)
	scoped.GET("/components/:id/env-configs/:envId/diff", wrap(middleware.ResourceComponent, "id", permmodels.ActionConfigRead, envConfigHandler.Diff)...)
	scoped.GET("/components/:id/chart-values", wrap(middleware.ResourceComponent, "id", permmodels.ActionConfigRead, envConfigHandler.GetChartValues)...)
	scoped.GET("/components/:id/variable-group-bindings", wrap(middleware.ResourceComponent, "id", permmodels.ActionConfigRead, variableGroupHandler.ListBindings)...)
	scoped.POST("/components/:id/variable-group-bindings", wrap(middleware.ResourceComponent, "id", permmodels.ActionConfigUpdate, variableGroupHandler.Bind)...)

	// D-S5-1: no WS / claim routes — execution is dispatched exclusively by
	// the in-hub executor and refluxes through the HTTPS exec-callback below.

	// Webhook 触发器（ui-12 §4.3）：挂根引擎、 bearer 之外 —— X-Webhook-Token
	// 即鉴权（与 G5 本地制品下载同一「token 即凭证」模式）。
	r.POST("/api/v1/webhooks/pipeline-triggers/:triggerId", triggerHandler.WebhookInvoke)

	// Local-driver signed storage routes (G5) — mounted on the root engine,
	// outside auth middleware: browser downloads carry no Authorization
	// header, the HMAC token IS the authorization.
	if artifactWire.local != nil {
		// The legacy signed PUT route sits outside the streaming-upload path;
		// without this cap its body is unbounded and can fill the disk.
		artifactWire.local.SetPutLimit(cfg.ArtifactStoreMaxSize)
		r.Any(artifactstorage.RoutePrefixPattern(), artifactWire.local.GinHandler())
	}

	// --- optional debug / docs endpoints ----------------------------------
	// pprof (off by default) is mounted on the same engine behind a flag so
	// it is never exposed in production unless explicitly enabled.
	if cfg.PprofEnabled {
		r.Any("/debug/pprof/*any", gin.WrapH(http.DefaultServeMux))
		applog.Infof("hub: pprof enabled at %s/debug/pprof/", cfg.Addr)
	}
	// Swagger UI (off by default) documents the API; enable only in dev/staging.
	if cfg.SwaggerEnabled {
		r.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))
		applog.Infof("hub: swagger UI enabled at %s/swagger/index.html", cfg.Addr)
	}

	// 守卫组路由表（scoped / platformGroup / auditGroup 的全部非安全方法模板）在
	// guard_tables.go；coordination drain 的登记与挂载同条件（census 双向断言）。
	guardedRoutes := guardedRoutes(coord)
	// #8 收口：fail-open 契约的机械对账（启动期 fail-fast）。所有 /api/v1
	// 写路由必须命中「规则表 ∪ RunnerFlowWhitelist ∪ 守卫组 ∪ 显式 pre-auth 面」。
	// 显式 pre-auth 面各有独立门、刻意不经 JWT+RBAC：
	//   /api/v1/auth/          —— BFF 登录端点（setupBFFAuth，未认证才会调）；
	//   /api/v1/storage/       —— 制品存储签名 URL 通道（机器流，HMAC 自校验）；
	//   /api/v1/alerts/webhook —— 告警 ingestion（配置了 HUB_ALERT_WEBHOOK_TOKEN 才挂载）；
	//   webhooks/pipeline-triggers/:triggerId —— 外部触发 webhook（自带触发凭据）。
	extra := []string{"/api/v1/auth/", "/api/v1/storage/", "/api/v1/alerts/webhook"}
	if err := middleware.AssertMutationCoverage(r, domainRules(), middleware.RunnerFlowWhitelist, guardedRoutes,
		extra, []string{"/api/v1/webhooks/pipeline-triggers/:triggerId"}); err != nil {
		applog.Fatalf("hub: %v", err)
	}

	// --- graceful startup / shutdown --------------------------------------
	// Use an explicit http.Server so we can stop accepting new connections and
	// drain in-flight requests on SIGINT/SIGTERM instead of hard-cutting them.
	srv := &http.Server{
		Addr:    cfg.Addr,
		Handler: r,
	}

	go func() {
		if cfg.TLSCertFile != "" && cfg.TLSKeyFile != "" {
			applog.Infof("hub: listening on %s (TLS)", cfg.Addr)
			if err := srv.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil && err != http.ErrServerClosed {
				applog.Fatalf("hub: server exited: %v", err)
			}
			return
		}
		applog.Infof("hub: listening on %s", cfg.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			applog.Fatalf("hub: server exited: %v", err)
		}
	}()

	// Wait for interrupt or terminate signal.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	applog.Infof("hub: shutting down ...")

	// Give in-flight requests up to 10s to finish, then force close.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		applog.Errorf("hub: forced shutdown (timeout): %v", err)
	}

	// 协调框架优雅停止（§4.6）：与 HTTP drain 同一例程——退出集群锁续约
	// （集体租约不置空锁行）、显式置空实例锁、删 worker 注册；与 HTTP 停服
	// 同序（先停接入，再让出协调身份）。
	if coord != nil {
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := coord.Drain(drainCtx); err != nil {
			applog.Errorf("hub: coordination drain error: %v", err)
		}
		drainCancel()
	}

	// Stop the dispatch sweeper goroutine now that the server is drained.
	cancel()

	// Release the DB pool after the HTTP server stops serving.
	if err := db.Close(gdb); err != nil {
		applog.Errorf("hub: db close error: %v", err)
	}
	applog.Infof("hub: server exiting")
}

// cascadeOrgChange is the §3.5 denormalized-org cascade for a service group
// moving to another org (shared/features/service-group.md). These org_id
// columns were stamped at write time from the group's org; without the
// rewrite the run center and role matching would keep filtering by the stale
// org. It runs inside the group row's own transaction (UpdateWithCascade).
func cascadeOrgChange(db *gorm.DB) catalogsvc.OrgCascade {
	return func(tx *gorm.DB, groupID, newOrgID uuid.UUID) error {
		// 每条语句的 component 范围都是「该服务群下服务所挂的全部组件」，各语句
		// 各自内联同一子查询（UPDATE 不支持共享 CTE 的多语句复用）。
		// pipeline_runs 没有 component_id 列，经 pipeline_id → pipelines.component_id 定位。
		stmts := []string{
			`UPDATE pipeline_runs SET org_id = $1 WHERE pipeline_id IN (
				SELECT p.id FROM pipelines p
				JOIN components c ON c.id = p.component_id
				JOIN services s ON s.id = c.service_id
				WHERE s.service_group_id = $2 AND c.deleted_at IS NULL)`,
			`UPDATE pipeline_approvals SET org_id = $1 WHERE component_id IN (
				SELECT c.id FROM components c
				JOIN services s ON s.id = c.service_id
				WHERE s.service_group_id = $2 AND c.deleted_at IS NULL)`,
			`UPDATE component_role_bindings SET org_id = $1 WHERE component_id IN (
				SELECT c.id FROM components c
				JOIN services s ON s.id = c.service_id
				WHERE s.service_group_id = $2 AND c.deleted_at IS NULL)`,
			`UPDATE service_role_bindings SET org_id = $1
			 WHERE (resource_type = 'service_group' AND resource_id = $2)
			    OR (resource_type = 'service' AND resource_id IN (
					SELECT id FROM services WHERE service_group_id = $2 AND deleted_at IS NULL))`,
		}
		for _, q := range stmts {
			if err := tx.Exec(q, newOrgID, groupID).Error; err != nil {
				return err
			}
		}
		return nil
	}
}

// orgAdminIDsOf resolves the caller's admin-org slugs (CurrentOrgAdmins) to
// local org ids via IDsBySlugs, the same resolveOrgIDs path the middleware
// uses for CurrentOrgs.
func orgAdminIDsOf(orgs *orgrepo.OrgRepository) func(c *gin.Context) ([]uuid.UUID, error) {
	return func(c *gin.Context) ([]uuid.UUID, error) {
		slugs := middleware.CurrentOrgAdmins(c)
		if len(slugs) == 0 {
			return nil, nil
		}
		m, err := orgs.IDsBySlugs(slugs)
		if err != nil {
			return nil, err
		}
		out := make([]uuid.UUID, 0, len(m))
		for _, id := range m {
			out = append(out, id)
		}
		return out, nil
	}
}
