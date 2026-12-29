package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// PipelineRun is the hub-side persisted record of a runner PipelineRun CR;
// powers the "运行记录" list. The CR itself is only kept in-cluster for a
// short TTL — this table is the long-term source of truth.
type PipelineRun struct {
	ID         uuid.UUID `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	PipelineID uuid.UUID `gorm:"type:uuid;not null;index" json:"pipelineId"`

	// EnvironmentID is the environment this run deploys to — the sole
	// integration anchor since targets retired (hub#117). NOT NULL: a run
	// always belongs to exactly one environment row.
	EnvironmentID uuid.UUID `gorm:"type:uuid;not null;index;index:idx_pipeline_runs_cr_env,priority:2" json:"environmentId"`

	// 反规范化归属（ui-12 §5.1 环境覆盖档 / §6.3 配额 org 维度）：触发时沿
	// pipeline→component 解析 org；解析不到留空（fail-open——归属是统计与
	// 指派精度问题，不挡触发）。见 run service 的 EnvironmentMetaStore。
	OrgID *uuid.UUID `gorm:"type:uuid;index" json:"orgId,omitempty"`

	// ConfigSnapshotID pins the component_env_configs version whose overrides
	// fed this run at trigger time, so the run detail can show exactly which
	// values produced it and a rerun can choose to keep or refresh them. nil =
	// the bound environment had no config document when the run was created
	// (every value came from the chart defaults / group vars / run inputs).
	ConfigSnapshotID *uuid.UUID `gorm:"type:uuid;index" json:"configSnapshotId,omitempty"`

	// Bridges this row to the live K8s object: kubectl get pipelinerun
	// {CRName} -n {CRNamespace} --context {environment}.
	// (cr_name, environment_id) 复合索引：GetByCRNameEnvironment 是每次 exec
	// 状态回流（ApplyStatus）的热点查询，无索引时退化为全表扫。
	CRName      string `gorm:"size:256;not null;index:idx_pipeline_runs_cr_env,priority:1" json:"crName"`
	CRNamespace string `gorm:"size:128;not null" json:"crNamespace"`

	CommitSHA string         `gorm:"size:64" json:"commitSha,omitempty"`
	Params    datatypes.JSON `gorm:"not null;default:'{}'" json:"params,omitempty"`

	// Records which pipelines.version this run's DAG was built from.
	PipelineVersion int `json:"pipelineVersion"`

	Phase runnerapi.PipelineRunPhase `gorm:"size:32;not null;default:Pending;index" json:"phase"`
	// TimeoutSeconds bounds the whole run (O-39, F4.3 运行治理): 0 = use the
	// platform default (RUN_DEFAULT_TIMEOUT, 1h when unset), never unbounded.
	// A started (or, if never started, created) run exceeding it is swept to
	// failed(reason=PipelineRunTimeout) by the background ticker. Mirrors the
	// task-level timeoutSeconds semantics at the run level.
	TimeoutSeconds int64  `gorm:"not null;default:0" json:"timeoutSeconds,omitempty"`
	TriggeredBy    string `gorm:"size:128" json:"triggeredBy,omitempty"`
	// TriggeredBySub 是认证层注入的身份快照（token sub；自动触发为 svc: 服务主体），
	// 与 triggeredBy（展示名/来源串）分离（plans/INITIATED-BY-ME-2026-12-09.md §3）：
	// 展示列可空可变，身份判定（审批中心「我发起的」/ 自审留痕）一律以本列为准。
	// 只由 hub handler / trigger service 写入，请求体不接受客户端值。
	TriggeredBySub string `gorm:"size:128;not null;default:''" json:"triggeredBySub,omitempty"`
	// TriggerSource is the invocation channel (manual/cron/webhook/event) —
	// the structured half of the 运行列表「触发方式」column (ui-12 §4.3).
	TriggerSource string `gorm:"size:16;not null;default:manual" json:"triggerSource,omitempty"`

	StartTime      *time.Time `json:"startTime,omitempty"`
	CompletionTime *time.Time `json:"completionTime,omitempty"`
	Message        string     `json:"message,omitempty"`

	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

func (PipelineRun) TableName() string { return "pipeline_runs" }
