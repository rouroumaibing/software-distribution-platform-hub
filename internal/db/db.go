package db

import (
	"fmt"
	"time"

	gormlogger "gorm.io/gorm/logger"

	artifactmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/artifact/models"
	catalogmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/catalog/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	componentmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	coordmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/coordination/models"
	credentialmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/credentials/models"
	environmentmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/environment/models"
	environmentgroupmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/environmentgroup/models"
	k8srbacmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/k8srbac"
	notificationmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/notification/models"
	orgmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	platformmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/platform/models"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Config holds the Postgres connection parameters plus connection-pool tuning.
// It mirrors the structured init used by the legacy go-devops-gin service
// (host/user/password/... and MaxIdle/MaxOpen/ConnMaxLifetime) while keeping
// DSN as the primary input for simple local/dev setups.
type Config struct {
	// DSN is the full Postgres connection string. Takes precedence when set.
	DSN string
	// LogLevel is the GORM log verbosity: silent / error / warn / info.
	LogLevel string

	// Pool tuning. Zero values fall back to sane defaults in Open.
	MaxIdleConns    int
	MaxOpenConns    int
	ConnMaxLifetime time.Duration
}

// Open connects to Postgres, applies connection-pool tuning, runs AutoMigrate
// over every hub table, and returns the *gorm.DB. The caller owns the
// connection and should defer db.Close.
func Open(cfg Config) (*gorm.DB, error) {
	level := gormlogger.Warn
	switch cfg.LogLevel {
	case "silent":
		level = gormlogger.Silent
	case "error":
		level = gormlogger.Error
	case "info":
		level = gormlogger.Info
	}

	gdb, err := gorm.Open(postgres.Open(cfg.DSN), &gorm.Config{
		Logger: gormlogger.Default.LogMode(level),
	})
	if err != nil && isMissingDatabaseError(err) {
		// 目标库不存在（SQLSTATE 3D000，典型于首次对接外部 RDS）：经 maintenance
		// 库自动建库后重试一次。自建 PG（initdb 预建库）与已存在库不进此分支。
		if _, cerr := createDatabaseIfMissing(cfg.DSN); cerr != nil {
			return nil, fmt.Errorf("bootstrap database: %w (open error: %w)", cerr, err)
		}
		gdb, err = gorm.Open(postgres.Open(cfg.DSN), &gorm.Config{
			Logger: gormlogger.Default.LogMode(level),
		})
	}
	if err != nil {
		return nil, err
	}

	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, err
	}

	idle := cfg.MaxIdleConns
	if idle <= 0 {
		idle = 10
	}
	open := cfg.MaxOpenConns
	if open <= 0 {
		open = 100
	}
	life := cfg.ConnMaxLifetime
	if life <= 0 {
		life = time.Hour
	}
	sqlDB.SetMaxIdleConns(idle)
	sqlDB.SetMaxOpenConns(open)
	sqlDB.SetConnMaxLifetime(life)

	if err := gdb.AutoMigrate(
		&orgmodels.Org{}, &orgmodels.ServiceTree{},
		// 组织归属关系（ACCESS-CONTROL §3）：主体（user sub / 组路径）↔ 组织
		// 的显式绑定 + 角色（member/admin），hub 侧组织维度的唯一真源。
		&orgmodels.OrgMember{},
		&catalogmodels.Service{},
		&componentmodels.Component{}, &componentmodels.ComponentConfig{}, &componentmodels.ComponentConfigHistory{},
		&componentmodels.ConfigSnapshot{}, &componentmodels.VariableGroup{}, &componentmodels.ComponentVariableGroupBinding{},
		&targetmodels.Target{},
		// 1:N runner 身份（RUNNER-IDENTITY-1N-2026-12-16 §2）：每 runner
		// 副本一行，独立凭据 + 轮换宽限列；targets 只留组级 enroll token。
		&targetmodels.RunnerInstance{},
		// §9.9 / §9.5 接入编排：hub 侧 agent 操作台账（exec / install / upgrade）
		// 及其流式输出分片（SSE 重放源，migration 0018）。
		&targetmodels.AgentOp{}, &targetmodels.AgentOpLog{},
		&environmentmodels.Environment{},
		&credentialmodels.Credential{},
		&environmentgroupmodels.EnvironmentGroup{},
		&pipelinemodels.Pipeline{}, &pipelinemodels.PipelineStage{}, &pipelinemodels.PipelineTaskTemplate{}, &pipelinemodels.PipelineVersion{},
		// 触发器配置（ui-12 §4.3 / N-21）：cron / webhook / event 三型。
		&pipelinemodels.PipelineTrigger{},
		&artifactmodels.Artifact{},
		&runmodels.PipelineRun{}, &runmodels.TaskRun{}, &runmodels.TaskRunAttempt{}, &runmodels.TaskRunLog{}, &runmodels.RolloutRun{}, &runmodels.Approval{}, &runmodels.DispatchJob{}, &runmodels.PipelineApproval{},
		// 审批策略（ui-12 §5.1 / 决策 #4）：组件默认 + 环境覆盖两档。
		&runmodels.ApprovalPolicy{},
		// 服务端通知已读游标（RUNNER-REFLUX-SPEC §6 / STATUS #20 hub 半边）。
		&notificationmodels.NotificationRead{},
		// §5.2 通知订阅（决策 #5 收敛：邮箱渠道）。
		&notificationmodels.Subscription{},
		// §2.4 第二档：Alertmanager 告警 ingestion（fingerprint 去重落库）。
		&notificationmodels.AlertNotification{},
		// §5.1 变更窗口 / §6.3 平台设置（平台级 KV，单表多 key）。
		&platformmodels.Setting{},
		// §6.1 依赖图（服务树治理）。
		&componentmodels.ComponentDependency{},
		// §6.4 个人访问令牌（S-1：只存哈希，明文一次）。
		&permmodels.PersonalAccessToken{},
		// 无 `users` 表（D3）—— hub 对身份无状态（ACCOUNT-PERMISSION-MODEL
		// §2.2），主体一律取 token `sub`。Role 仍保留（V1 `roles` 表本身不在
		// D3 的确认范围内，见 plans/UNIMPLEMENTED-MODULES-PLAN.md §14）。
		&permmodels.Role{}, &permmodels.ComponentRoleBinding{},
		&permmodels.PlatformRole{}, &permmodels.PlatformRoleBinding{}, &permmodels.ComponentRole{},
		// ACCOUNT-PERMISSION-MODEL §3 / §5.1③ / §6 / §7.2 — the four tables
		// that complete the permission model.
		&permmodels.ResourceOwnership{}, &permmodels.RoleAPIMapping{},
		&permmodels.AuditLog{}, &permmodels.PermissionRequest{},
		// ACCESS-CONTROL §7 / §8 — K8s RBAC 授权层绑定台账（hub 侧单表，
		// 对接 client-go 下发的 CRB/Role 的主体名与签发 hash）。
		&k8srbacmodels.ClusterBinding{},
		// 协调框架（coordination-design.md §3.1）——租约表（集群锁/实例锁/
		// 一次性任务锁共用）与 worker 注册+心跳表，全部协调状态的唯一真源。
		&coordmodels.Lease{}, &coordmodels.Worker{},
	); err != nil {
		return nil, err
	}
	// 外部库既有表可能是无唯一约束旧形态（AutoMigrate 改不了既有约束），
	// 补唯一索引保住 KV 语义（同 key 并发写入收敛为一行）。
	if err := ensurePlatformSettingsKeyUnique(gdb); err != nil {
		return nil, err
	}

	logger.Infof("db: connected (pool idle=%d open=%d life=%s), auto-migrate complete", idle, open, life)
	return gdb, nil
}

// Close releases the underlying SQL connection pool.
func Close(gdb *gorm.DB) error {
	if gdb == nil {
		return nil
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}
