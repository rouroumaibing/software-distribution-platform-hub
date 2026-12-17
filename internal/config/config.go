package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/db"
)

// AuthMode selects how the hub authenticates API callers. "oidc" is the only
// valid value; the hub has no unauthenticated mode.
type AuthMode string

const (
	// AuthModeOIDC verifies bearer tokens against the configured Keycloak issuer.
	AuthModeOIDC AuthMode = "oidc"
)

// Config holds every runtime tunable for the hub. Values come from env vars
// with the defaults shown below, so a local `go run ./cmd/hub` works with
// zero configuration beyond Postgres on localhost and the Keycloak settings
// Validate requires.
type Config struct {
	// Addr is the host:port the HTTP + gateway server listens on.
	Addr string
	// TLSCertFile / TLSKeyFile, when both set, make the server serve TLS on
	// Addr (used behind Envoy Gateway with a BackendTLSPolicy validating the
	// hub cert). Empty => plaintext HTTP (dev / direct-to-pod).
	TLSCertFile string
	TLSKeyFile  string
	// TLSCAFile is the CA bundle the join-bundle endpoint hands to runner
	// installers (ADR-0002). Empty falls back to a ca.crt sibling of
	// TLSCertFile when that is set.
	TLSCAFile string
	// PublicURL is the externally reachable gateway base URL (scheme + host +
	// port, e.g. https://www.sdpworkflow.com:8443). It anchors the runner
	// join-bundle (ADR-0002); empty disables that endpoint (501).
	PublicURL string
	// GatewayPath is the WebSocket route Runners dial into, e.g. /gateway/ws.
	GatewayPath string
	// GatewayCredentialRotation is the per-target credential rotation sweep
	// interval (RUNNER-ENROLL-ONLY-2026-12-16 §1). Zero or negative disables
	// the sweep — dev / local only; production deployments should keep it on.
	GatewayCredentialRotation time.Duration

	// --- in-hub executor (RUNNER-INHUB-EXECUTOR-2026-12-17 §5) -------------
	// ExecEnabled switches apply-run dispatch from the WS agent track to the
	// in-hub executor: apply dispatch jobs are stamped exec_kind and claimed
	// by the executor's CAS loop, which launches one runner-image Job per row.
	// Off (default) = legacy behavior; the flip is per-deployment so the
	// runner-side exec mode can lag.
	ExecEnabled bool
	// ExecImage is the runner image execution Jobs run (required when
	// ExecEnabled; startup skips the executor loop with a warning otherwise).
	ExecImage string
	// ExecNamespace is the hub namespace Jobs are created in; empty falls
	// back to the pod's own namespace (KUBERNETES_NAMESPACE) then "default".
	ExecNamespace string
	// ExecCallbackBase is the https base URL containers reflux to
	// (scheme + host [+ path prefix]); the full URL is
	// {base}/api/v1/runs/{runID}/exec-callback. Empty falls back to PublicURL.
	ExecCallbackBase string
	// ExecCAFile is the platform CA bundle mounted into Jobs as the trust
	// anchor for the callback endpoint (sdp-ca). Empty = no CA injected.
	ExecCAFile string
	// ExecConcurrency caps concurrently running Jobs per hub instance.
	ExecConcurrency int
	// ExecTimeout bounds one execution round before the reaper reclaims it.
	ExecTimeout time.Duration
	// ExecTick is the executor claim-loop interval.
	ExecTick time.Duration
	// DBDSN is the Postgres connection string.
	DBDSN string
	// AuthMode is the explicit authentication mode; only "oidc" is valid and
	// unset is equivalent.
	AuthMode AuthMode
	// KeycloakIssuer is the OIDC issuer URL. Required: Validate fails when
	// it is empty.
	KeycloakIssuer string
	// KeycloakRedirectURI is the console OIDC redirect URI handed to the BFF
	// session layer. Empty lets the auth setup derive it.
	KeycloakRedirectURI string
	// KeycloakClientID is the console's public login client (sdp-console), used
	// for the password grant and the OIDC code flow.
	KeycloakClientID string
	// KeycloakResourceClientID is the hub's own resource client (sdp-backend).
	// The API bearer/azp verification path checks tokens were issued for THIS
	// client (AUTH-ARCHITECTURE §2.1 / D2); it differs from KeycloakClientID,
	// the public login client.
	KeycloakResourceClientID string
	// KeycloakAdminClientID is the confidential client the hub uses as a
	// service account for the directory proxy (user/group CRUD) and the BFF
	// login flow. Defaults to "sdp-backend" when a secret is configured.
	KeycloakAdminClientID string
	// KeycloakAdminClientSecret is the sdp-backend client secret. Required:
	// Validate fails when it is empty — it feeds the directory proxy and the
	// BFF login flow.
	KeycloakAdminClientSecret string
	// LoginModeSeed is the initial protocol-layer login mode (default|keycloak)
	// seeded into the DB on first boot; subsequent switches persist in the DB
	// (AUTH-ARCHITECTURE §2).
	LoginModeSeed string
	// LogLevel is the GORM log verbosity: silent / error / warn / info.
	LogLevel string
	// BindingReapInterval is how often the expired-grant reaper runs
	// (ACCOUNT-PERMISSION-MODEL §7.4). Zero/negative disables the loop.
	BindingReapInterval time.Duration
	// ApprovalTimeoutInterval is how often pending approvals are checked
	// against their task's declared timeout and auto-rejected (B-11 审批超时).
	// 默认 60s：这是**行为正确性**（用户故事要求"超时后自动失败，而不是无限期
	// 挂起"），不是可选的运维优化，故默认开启；≤0 关闭。
	ApprovalTimeoutInterval time.Duration

	// TriggerTickInterval is the cron trigger scheduler's tick cadence
	// (ui-12 §4.3 / N-21). 默认 60s（分钟级 cron 的粒度下限）；≤0 关闭调度。
	TriggerTickInterval time.Duration

	// DB pool tuning (optional; db.Open applies sane defaults when zero).
	DBMaxIdleConns    int
	DBMaxOpenConns    int
	DBConnMaxLifetime time.Duration

	// PprofEnabled mounts net/http/pprof handlers under /debug/pprof on the
	// same engine. Off by default so profiling endpoints are never exposed in
	// production unless explicitly enabled.
	PprofEnabled bool

	// SwaggerEnabled mounts the Swagger UI at /swagger/index.html. Off by
	// default to avoid publishing API docs in production.
	SwaggerEnabled bool

	// --- artifact object storage (G5) ---------------------------------------
	// ArtifactStoreDriver selects the backend: "filesystem" (the default —
	// a PVC-backed directory served by the hub; "local" is kept as a
	// compatibility alias), "s3" (any customer-provided S3-compatible
	// store), or "" (= filesystem). The platform ships no object store.
	ArtifactStoreDriver string
	// ArtifactIdentityEnforce gates the §7 filesystem identity startup check
	// （.store-id ↔ platform_settings 记录比对）。chart 是拓扑真源：制品根挂
	// 持久卷（PVC/NFS）时置 true；pvcEnabled=false 的过渡态下制品根是每容器
	// 临时目录、随容器重建漂移，比对在拓扑上不可能通过，置 false 跳过
	// （外部 DB 残留记录由部署流程复位）。
	ArtifactIdentityEnforce bool
	// ArtifactStoreMaxSize caps one streaming upload body in bytes (the
	// PUT /runs/{id}/artifacts/{name} endpoint). 0 = unbounded.
	ArtifactStoreMaxSize int64
	// S3 driver settings (endpoint like "minio.infra:9000").
	ArtifactStoreEndpoint   string
	ArtifactStoreAccessKey  string
	ArtifactStoreSecretKey  string
	ArtifactStoreSessionTok string
	ArtifactStoreBucket     string
	ArtifactStoreRegion     string
	ArtifactStoreSecure     bool
	// ArtifactStoreAutoCreateBucket lets a fresh MinIO bootstrap create its
	// bucket at start-up. Cloud profiles should leave this false.
	ArtifactStoreAutoCreateBucket bool
	// Local driver settings: root dir + the base URL minted into signed links
	// (must be reachable from browsers, i.e. the hub's public address).
	ArtifactStoreLocalRoot string
	ArtifactStorePublicURL string
	// SignSecret authenticates local-driver URLs. It is a distinct trust
	// purpose from the gateway's per-target credentials and must be set
	// explicitly in local mode.
	ArtifactStoreSignSecret string
	// RunTokenSecret signs the per-run short-lived tokens (SDP_RUN_TOKEN,
	// runner-auth.md §3). Precedence: RUN_TOKEN_SECRET wins, then
	// ARTIFACT_STORE_SIGN_SECRET (same-process trust anchor), else an
	// ephemeral per-boot random key (dev only — tokens die on restart).
	RunTokenSecret string
	// Presigned/signed URL lifetime.
	ArtifactStoreURLExpiry time.Duration
	// ArtifactReconcileInterval is how often the report-only orphan
	// reconciliation runs (backlog B-16 对账). **Zero disables it** — the job
	// lists the object store, whose cost grows with the bucket, so it is
	// opt-in (set ARTIFACT_RECONCILE_INTERVAL=86400 for a daily pass).
	ArtifactReconcileInterval time.Duration
	// ArtifactReconcilePrefix scopes the object listing (e.g. "components/").
	// Empty means the whole store.
	ArtifactReconcilePrefix string
	// ArtifactGCInterval is how often the retention garbage collector runs
	// (backlog B-16 收口：让 `expires_at` 真正生效). **Zero disables it** —
	// 一个会删数据的作业不该由一次部署悄悄打开（set ARTIFACT_GC_INTERVAL=3600
	// for an hourly pass）。
	ArtifactGCInterval time.Duration
	// ArtifactUploadStaleAfter bounds how long an uploading row may survive
	// before the GC removes it (crashed uploads, §11 pass 2 of
	// object-storage-switch.md). Follows ArtifactGCInterval's gate.
	ArtifactUploadStaleAfter time.Duration
	// ArtifactTmpMaxAge bounds staging-file survival in the store's .tmp
	// directory (§11 pass 3).
	ArtifactTmpMaxAge time.Duration
	// ArtifactOrphanGrace is the no-delete window for store objects with no
	// DB row (§11 pass 4): reconciliation deletes an orphan only when its
	// mtime is older than this. Zero uses the service default (24h).
	ArtifactOrphanGrace time.Duration

	// JobServiceAccount (G-1, env SDP_JOB_SERVICE_ACCOUNT) is the
	// ServiceAccount name injected into every dispatched PipelineRunSpec so
	// execution Jobs run with deploy permissions instead of the namespace's
	// default SA (which cannot deploy). The runner side idempotently creates
	// this SA + a least-privilege deploy Role/RoleBinding in the run
	// namespace before creating Jobs. Empty disables injection (legacy
	// behavior: Jobs run as the namespace default SA).
	JobServiceAccount string
	// ArtifactGCBatch bounds how many expired rows one GC pass touches. Zero
	// falls back to service.DefaultArtifactGCBatch. The bound matters because
	// each row costs one blocking object-store call.
	ArtifactGCBatch int

	// RunSweepInterval is how often the run background loop fires: O-39
	// run-level timeout sweeps and O-41 queued-run promotion (set
	// RUN_SWEEP_INTERVAL=60 for a minute pass). **Zero disables the loop** —
	// 同 ArtifactGCInterval：会改运行状态的作业不由部署悄悄打开。
	RunSweepInterval time.Duration

	// RunConcurrencyLimit is the O-41 max active runs per pipeline before a
	// 'queue' policy parks new runs as PendingQueue. Zero falls back to
	// run service DefaultRunConcurrencyLimit.
	RunConcurrencyLimit int

	// PendingDeliveryInterval is the cadence of the per-instance pending
	// dispatch delivery pump (SDP_PENDING_DELIVERY_INTERVAL seconds). The
	// gateway connection registry is per-pod state: when a trigger lands on
	// a replica that does not hold the target's WS connection, the job waits
	// in pending state and the connection-owning replica delivers it within
	// this interval instead of the Runner's 30s claim poll. Zero falls back
	// to the run service 1s default.
	PendingDeliveryInterval time.Duration

	// DispatchDeliveryTimeout bounds how long a dispatch job may sit in a
	// post-CAS state (dispatching/dispatched) before the lost-delivery reaper
	// reclaims it (DISPATCH_DELIVERY_TIMEOUT seconds). Covers the hub-restart
	// window between the delivery CAS and the terminal mark, and handoffs
	// whose payload provably never landed (run still pre-apply). Zero falls
	// back to the run service 5m default.
	DispatchDeliveryTimeout time.Duration

	// --- data lifecycle retention (O-37) ------------------------------------
	// All thresholds default to 0 (disabled). A non-negative value is
	// validated at startup; negative retention values are rejected.
	AuditLogRetentionDays    int
	RunLogRetentionDays      int
	ArtifactVersionRetention int
	RetentionGCBatch         int
	// RetentionGCInterval is the period of the retention loop; 0 disables it.
	RetentionGCInterval time.Duration

	// --- HTTP edge policy ---------------------------------------------------
	// RateLimitRPS is the per-IP requests/second budget; 0 disables limiting.
	RateLimitRPS float64
	// RateLimitBurst is the token-bucket burst. Computed from RateLimitRPS
	// when HUB_RATE_LIMIT_BURST is unset (2*rps+1).
	RateLimitBurst int
	// CORSOrigins holds the explicit allow-list; empty means CORS untouched.
	CORSOrigins []string

	// --- hub 协调框架（coordination-design.md §2.8） ------------------------
	// DualClusterEnabled（ENABLE_DUALCLUSTER）打开共享 PG 租约两级选主
	// （集群锁 + 实例锁）与分片消费框架；关闭（默认）时不装配任何协调件，
	// 行为与单实例现状等价。
	DualClusterEnabled bool
	// CoordinationClusterID（SDP_CLUSTER_ID）是集群锁身份：主备两套部署取
	// 不同值；启用协调时必填。
	CoordinationClusterID string
	// 续约间隔 / 租约 TTL / 心跳窗（默认 2s / 10s / 10s；TTL=5 个续约周期，
	// 接管最坏 ≈12s）。
	CoordinationRenewalInterval time.Duration
	CoordinationLeaseTTL        time.Duration
	CoordinationHeartbeatWindow time.Duration
	// 崩溃 worker 行的清理阈值（无 drain 的实例）；心跳过期剔除即正确性
	// 门，此阈值只做行清理。
	CoordinationStaleHorizon time.Duration
	// 分片映射的分片总数与分片队列调参（§2.4/§2.8）。
	CoordinationShardCount        int
	CoordinationQueueCapacity     int
	CoordinationRefillInterval    time.Duration
	CoordinationConsumeRate       int
	CoordinationConsumeTimeoutSec int

	// --- §5.2 邮件渠道（决策 #5 收敛：本期仅邮箱） -------------------------
	// SMTP 全空 = 渠道未配置：订阅端点可用、分发为受控 no-op（NoopMailer），
	// 站内通知中心不受影响。
	SMTPHost     string
	SMTPPort     int
	SMTPFrom     string
	SMTPUsername string
	SMTPPassword string

	// §2.4 第二档：告警 ingestion 端点（免 JWT）的共享 token 门。空 = 不校验
	// （启动告警，仅限内网/测试）；非空时校验 Authorization: Bearer 或 ?token=。
	AlertWebhookToken string

	// --- package version matrix (§9.10) -----------------------------------
	// Read from the package-versions ConfigMap (hub chart renders it from
	// build/hub/versions.yaml). Surfaced by GET /package-versions so the
	// console can show the deployed component versions and the runner
	// install/upgrade flow can pick a target version. Dev mode (no CM) falls
	// back to "dev".
	PackageVersionConsole string
	PackageVersionHub     string
	PackageVersionRunner  string

	// parseIssues records env values that failed strict parsing. Validate
	// surfaces them so a typo fails startup instead of silently degrading.
	parseIssues []string
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getenvInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func getenvInt64(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func getenvBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		return v == "true" || v == "1" || v == "yes"
	}
	return def
}

// getenvDuration parses a Go duration env var (e.g. "24h", "30m"); "0" or
// an unset var yields the default. A malformed value keeps the default so a
// typo cannot silently disable a sweep.
func getenvDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// strictInt parses an int env var, recording an issue on malformed input.
func strictInt(key string, def int, issues *[]string) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		*issues = append(*issues, fmt.Sprintf("%s=%q is not an integer", key, v))
		return def
	}
	return n
}

// strictFloat parses a float env var, recording an issue on malformed input.
func strictFloat(key string, def float64, issues *[]string) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		*issues = append(*issues, fmt.Sprintf("%s=%q is not a number", key, v))
		return def
	}
	return f
}

// Load reads configuration from the environment.
func Load() *Config {
	var issues []string

	rps := strictFloat("HUB_RATE_LIMIT_RPS", 0, &issues)
	burstDefault := int(rps*2) + 1
	burst := strictInt("HUB_RATE_LIMIT_BURST", burstDefault, &issues)
	mode := parseAuthMode()
	corsOrigins := parseCORSOrigins()

	return &Config{
		Addr:                      getenv("HUB_ADDR", ":8080"),
		TLSCertFile:               os.Getenv("HUB_TLS_CERT_FILE"),
		TLSKeyFile:                os.Getenv("HUB_TLS_KEY_FILE"),
		TLSCAFile:                 os.Getenv("HUB_TLS_CA_FILE"),
		PublicURL:                 os.Getenv("HUB_PUBLIC_URL"),
		GatewayPath:               getenv("GATEWAY_PATH", "/gateway/ws"),
		GatewayCredentialRotation: getenvDuration("GATEWAY_CREDENTIAL_ROTATION", 24*time.Hour),
		ExecEnabled:               getenvBool("EXEC_ENABLED", false),
		ExecImage:                 os.Getenv("EXEC_IMAGE"),
		ExecNamespace:             getenv("EXEC_NAMESPACE", getenv("KUBERNETES_NAMESPACE", "")),
		ExecCallbackBase:          os.Getenv("EXEC_CALLBACK_BASE"),
		ExecCAFile:                os.Getenv("EXEC_CA_FILE"),
		ExecConcurrency:           getenvInt("EXEC_CONCURRENCY", 8),
		ExecTimeout:               time.Duration(getenvInt("EXEC_TIMEOUT", 1800)) * time.Second,
		ExecTick:                  time.Duration(getenvInt("EXEC_TICK_MS", 1000)) * time.Millisecond,
		DBDSN:                     getenv("DB_DSN", "postgres://postgresql:postgresql%40123@localhost:5432/CMDB?sslmode=disable"),
		AuthMode:                  mode,
		KeycloakIssuer:            os.Getenv("KEYCLOAK_ISSUER"),
		KeycloakRedirectURI:       os.Getenv("KEYCLOAK_REDIRECT_URI"),
		KeycloakClientID:          getenv("KEYCLOAK_CLIENT_ID", "sdp-console"),
		KeycloakResourceClientID:  getenv("KEYCLOAK_RESOURCE_CLIENT_ID", "sdp-backend"),
		KeycloakAdminClientID:     getenv("KEYCLOAK_ADMIN_CLIENT_ID", "sdp-backend"),
		KeycloakAdminClientSecret: os.Getenv("KEYCLOAK_ADMIN_CLIENT_SECRET"),
		LoginModeSeed:             getenv("LOGIN_MODE", "default"),
		LogLevel:                  getenv("LOG_LEVEL", "warn"),
		DBMaxIdleConns:            getenvInt("DB_MAX_IDLE_CONNS", 10),
		DBMaxOpenConns:            getenvInt("DB_MAX_OPEN_CONNS", 100),
		DBConnMaxLifetime:         time.Duration(getenvInt("DB_CONN_MAX_LIFETIME", 3600)) * time.Second,
		BindingReapInterval:       time.Duration(getenvInt("BINDING_REAP_INTERVAL", 3600)) * time.Second,
		// 60s 一轮：审批超时的粒度是分钟级，扫得比这更勤没有收益（每轮只是一次
		// "取 Pending 行"的索引查询）。
		ApprovalTimeoutInterval: time.Duration(getenvInt("APPROVAL_TIMEOUT_INTERVAL", 60)) * time.Second,
		TriggerTickInterval:     time.Duration(getenvInt("TRIGGER_TICK_INTERVAL", 60)) * time.Second,
		PprofEnabled:            getenvBool("HUB_PPROF_ENABLED", false),
		SwaggerEnabled:          getenvBool("HUB_SWAGGER_ENABLED", false),

		// 默认 filesystem：开箱即用的磁盘后端（PVC 挂载）；s3 转客户自备存储。
		ArtifactStoreDriver:           getenv("ARTIFACT_STORE_DRIVER", "filesystem"),
		ArtifactStoreMaxSize:          getenvInt64("ARTIFACT_STORE_MAX_SIZE", 2<<30), // 2Gi
		ArtifactStoreEndpoint:         os.Getenv("ARTIFACT_STORE_ENDPOINT"),
		ArtifactStoreAccessKey:        os.Getenv("ARTIFACT_STORE_ACCESS_KEY"),
		ArtifactStoreSecretKey:        os.Getenv("ARTIFACT_STORE_SECRET_KEY"),
		ArtifactStoreSessionTok:       os.Getenv("ARTIFACT_STORE_SESSION_TOKEN"),
		ArtifactStoreBucket:           os.Getenv("ARTIFACT_STORE_BUCKET"),
		ArtifactStoreRegion:           os.Getenv("ARTIFACT_STORE_REGION"),
		ArtifactStoreSecure:           getenvBool("ARTIFACT_STORE_SECURE", false),
		ArtifactIdentityEnforce:       getenvBool("SDP_ARTIFACT_IDENTITY_ENFORCE", true),
		ArtifactStoreAutoCreateBucket: getenvBool("ARTIFACT_STORE_AUTO_CREATE_BUCKET", false),
		ArtifactStoreLocalRoot:        getenv("ARTIFACT_STORE_LOCAL_ROOT", "./data/artifacts"),
		ArtifactStorePublicURL:        getenv("ARTIFACT_STORE_PUBLIC_URL", "http://localhost:8080"),
		ArtifactStoreSignSecret:       os.Getenv("ARTIFACT_STORE_SIGN_SECRET"),
		RunTokenSecret:                os.Getenv("RUN_TOKEN_SECRET"),
		ArtifactStoreURLExpiry:        time.Duration(getenvInt("ARTIFACT_STORE_URL_EXPIRY", 900)) * time.Second,
		// 默认 0 = 关闭（见字段注释）：对账要列对象存储，成本随桶增长，显式开启。
		ArtifactReconcileInterval: time.Duration(getenvInt("ARTIFACT_RECONCILE_INTERVAL", 0)) * time.Second,
		ArtifactReconcilePrefix:   os.Getenv("ARTIFACT_RECONCILE_PREFIX"),
		// 默认 0 = 关闭：保留期 GC 会**删**制品，必须显式开启。
		ArtifactGCInterval: time.Duration(getenvInt("ARTIFACT_GC_INTERVAL", 0)) * time.Second,
		// GC 生命周期第 2/3/4 件事的阈值（秒）：uploading 行判死（默认 24h）、
		// .tmp 残留回收（默认 1h）、孤儿免删宽限（默认 24h，0 用服务默认）。
		// 与 artifact service 的 Default* 常量保持一致。
		ArtifactUploadStaleAfter: time.Duration(getenvInt("ARTIFACT_UPLOAD_STALE_SECONDS", 24*3600)) * time.Second,
		ArtifactTmpMaxAge:        time.Duration(getenvInt("ARTIFACT_TMP_MAX_AGE_SECONDS", 3600)) * time.Second,
		ArtifactOrphanGrace:      time.Duration(getenvInt("ARTIFACT_ORPHAN_GRACE_SECONDS", 0)) * time.Second,
		ArtifactGCBatch:          getenvInt("ARTIFACT_GC_BATCH", 0),
		// 默认 0 = 关闭（见字段注释）：O-39 超时清扫 + O-41 排队唤醒显式开启。
		RunSweepInterval:        time.Duration(getenvInt("RUN_SWEEP_INTERVAL", 0)) * time.Second,
		RunConcurrencyLimit:     getenvInt("RUN_CONCURRENCY_LIMIT", 0),
		PendingDeliveryInterval: time.Duration(getenvInt("SDP_PENDING_DELIVERY_INTERVAL", 1)) * time.Second,
		DispatchDeliveryTimeout: time.Duration(getenvInt("DISPATCH_DELIVERY_TIMEOUT", 0)) * time.Second,

		// 数据生命周期保留：默认全关，解析错误由 Validate 报告。
		AuditLogRetentionDays:    strictInt("HUB_AUDIT_LOG_RETENTION_DAYS", 0, &issues),
		RunLogRetentionDays:      strictInt("HUB_RUN_LOG_RETENTION_DAYS", 0, &issues),
		ArtifactVersionRetention: strictInt("HUB_ARTIFACT_VERSION_RETENTION", 0, &issues),
		RetentionGCBatch:         strictInt("HUB_RETENTION_GC_BATCH", 0, &issues),
		RetentionGCInterval:      time.Duration(strictInt("HUB_RETENTION_GC_INTERVAL", 0, &issues)) * time.Second,

		// HTTP 边缘策略：RPS=0 关闭限流；burst 默认 2*rps+1。
		RateLimitRPS:   rps,
		RateLimitBurst: burst,
		CORSOrigins:    corsOrigins,

		// 协调框架：默认关闭（§2.8 退化口径——不装配、行为同单实例现状）。
		DualClusterEnabled:            getenvBool("ENABLE_DUALCLUSTER", false),
		CoordinationClusterID:         os.Getenv("SDP_CLUSTER_ID"),
		CoordinationRenewalInterval:   time.Duration(getenvInt("SDP_COORDINATION_RENEWAL_INTERVAL", 2)) * time.Second,
		CoordinationLeaseTTL:          time.Duration(getenvInt("SDP_COORDINATION_LEASE_TTL", 10)) * time.Second,
		CoordinationHeartbeatWindow:   time.Duration(getenvInt("SDP_COORDINATION_HEARTBEAT_WINDOW", 10)) * time.Second,
		CoordinationStaleHorizon:      time.Duration(getenvInt("SDP_COORDINATION_STALE_HORIZON", 3600)) * time.Second,
		CoordinationShardCount:        getenvInt("SDP_COORDINATION_SHARD_COUNT", 16),
		CoordinationQueueCapacity:     getenvInt("SDP_COORDINATION_QUEUE_CAPACITY", 64),
		CoordinationRefillInterval:    time.Duration(getenvInt("SDP_COORDINATION_REFILL_INTERVAL", 5)) * time.Second,
		CoordinationConsumeRate:       getenvInt("SDP_COORDINATION_CONSUME_RATE", 10),
		CoordinationConsumeTimeoutSec: getenvInt("SDP_COORDINATION_CONSUME_TIMEOUT", 0),

		// §5.2 邮件渠道：全空 = 渠道未配置（订阅可存、分发 no-op）。
		SMTPHost:     getenv("SMTP_HOST", ""),
		SMTPPort:     getenvInt("SMTP_PORT", 587),
		SMTPFrom:     getenv("SMTP_FROM", ""),
		SMTPUsername: getenv("SMTP_USERNAME", ""),
		SMTPPassword: getenv("SMTP_PASSWORD", ""),

		AlertWebhookToken: getenv("HUB_ALERT_WEBHOOK_TOKEN", ""),

		// G-1：注入执行 Job 的 SA 名；runner 会在运行命名空间幂等 ensure
		// 该 SA + 最小部署 Role/RoleBinding。置空则回到旧行为（default SA）。
		JobServiceAccount: getenv("SDP_JOB_SERVICE_ACCOUNT", "sdp-deploy"),

		// Package version matrix (§9.10): defaults to "dev" when the CM is not
		// mounted (local `go run`, or a deploy that hasn't rendered it). The
		// deployed hub always gets these from the package-versions ConfigMap.
		PackageVersionConsole: getenv("PACKAGE_VERSION_CONSOLE", "dev"),
		PackageVersionHub:     getenv("PACKAGE_VERSION_HUB", "dev"),
		PackageVersionRunner:  getenv("PACKAGE_VERSION_RUNNER", "dev"),

		parseIssues: issues,
	}
}

// parseAuthMode resolves the explicit auth mode override; only "oidc" is a
// valid value. Unset is equivalent to oidc — the hub has no unauthenticated
// mode, and Validate fails closed when KEYCLOAK_ISSUER is missing.
func parseAuthMode() AuthMode {
	mode := AuthMode(strings.TrimSpace(getenv("SDP_AUTH_MODE", "")))
	if mode == "" {
		return AuthModeOIDC
	}
	return mode
}

// parseCORSOrigins splits the comma-separated allowlist, dropping empties.
func parseCORSOrigins() []string {
	var origins []string
	if raw := os.Getenv("HUB_CORS_ORIGINS"); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				origins = append(origins, trimmed)
			}
		}
	}
	return origins
}

// Validate checks parsed values and explicit-mode invariants. The hub calls
// it once at startup so a bad env value is a loud failure, not a silent
// fallback to a different runtime policy.
func (c *Config) Validate() error {
	var errs []string
	errs = append(errs, c.parseIssues...)
	if m := c.EffectiveAuthMode(); m != AuthModeOIDC {
		errs = append(errs, fmt.Sprintf("SDP_AUTH_MODE=%q: only %q is supported", m, AuthModeOIDC))
	}
	// Fail-closed: auth is unconditionally wired, so a missing issuer is a
	// startup failure, never a silent fallback to an unauthenticated mode.
	if c.KeycloakIssuer == "" {
		errs = append(errs, "KEYCLOAK_ISSUER is required")
	}
	if c.KeycloakAdminClientSecret == "" {
		errs = append(errs, "KEYCLOAK_ADMIN_CLIENT_SECRET is required (BFF login, directory proxy)")
	}
	if c.AuditLogRetentionDays < 0 || c.RunLogRetentionDays < 0 ||
		c.ArtifactVersionRetention < 0 || c.RetentionGCBatch < 0 {
		errs = append(errs, "retention thresholds and batch must be non-negative")
	}
	if c.RateLimitRPS < 0 || c.RateLimitBurst < 0 {
		errs = append(errs, "rate limit values must be non-negative")
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid config: %s", strings.Join(errs, "; "))
	}
	return nil
}

// DBConfig builds the structured database config consumed by db.Open, folding
// the env-based pool tuning into the DSN-based connection config.
func (c *Config) DBConfig() db.Config {
	return db.Config{
		DSN:             c.DBDSN,
		LogLevel:        c.LogLevel,
		MaxIdleConns:    c.DBMaxIdleConns,
		MaxOpenConns:    c.DBMaxOpenConns,
		ConnMaxLifetime: c.DBConnMaxLifetime,
	}
}

// EffectiveAuthMode returns the normalized mode; "oidc" is the only value it
// can produce.
func (c *Config) EffectiveAuthMode() AuthMode {
	if c.AuthMode != "" {
		return c.AuthMode
	}
	return AuthModeOIDC
}
