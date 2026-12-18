package models

import (
	"encoding/json"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// Pipeline is a definition-level template (e.g. "构建流水线","发布流水线").
type Pipeline struct {
	common.Base
	// 名字唯一性只作用于"未软删"的行。pipeline 是软删的（common.Base），所以一个
	// 不含 deleted_at 的 unique(component_id, name) 会让删掉的流水线把名字永久占住
	// ——再建同名流水线直接唯一键冲突 500。partial unique index 让已删流水线的名字
	// 可被复用，同时仍禁止同一组件下出现两条同名活流水线。
	// DDL 侧同义声明见 migrations/0001_init_schema.sql 与 0006_pipeline_active_uniqueness.sql。
	ComponentID uuid.UUID `gorm:"type:uuid;not null;index;uniqueIndex:idx_pipelines_component_name_active,where:deleted_at IS NULL" json:"componentId"`
	Name        string    `gorm:"size:128;not null;uniqueIndex:idx_pipelines_component_name_active,where:deleted_at IS NULL" json:"name"`
	Kind        string    `gorm:"size:32;not null;default:custom" json:"kind"` // build/release/custom
	Description string    `json:"description"`
	CreatedBy   string    `gorm:"size:128" json:"createdBy,omitempty"`

	// Version increments on every structural edit; a PipelineRun records
	// which version it was triggered with.
	Version int `gorm:"not null;default:1" json:"version"`

	// ConcurrencyPolicy is the O-41 same-pipeline trigger policy (F4.2):
	// allow = multiple concurrent runs (default, legacy behavior);
	// forbid = reject a new trigger while an active run exists (409);
	// queue = hold the new run as PendingQueue until capacity frees up.
	ConcurrencyPolicy string `gorm:"size:16;not null;default:allow" json:"concurrencyPolicy"`

	// EnvType is the pipeline's environment scope (kubernetes | vm): the kind
	// of target every run of this pipeline executes on. It is fixed at
	// creation and inherited by the editor; a trigger whose selected target
	// has a different envType is rejected rather than silently ignored. It
	// decides which task fields are meaningful (vm tasks carry no image /
	// privileged / releaseConfig — the shell exit code is the outcome).
	EnvType string `gorm:"size:16;not null;default:kubernetes" json:"envType"`

	// Params is the runtime-parameter declaration (ui-12 §5.3, N-26):
	// []ParamDecl as JSON. It drives the trigger dialog's form and seeds
	// defaults in the trigger-time param resolution (run inputs override).
	Params datatypes.JSON `json:"params,omitempty"`
}

// ParamDecl declares one runtime parameter of a pipeline.
type ParamDecl struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"` // string | number | boolean | choice
	Default     string   `json:"default,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Options     []string `json:"options,omitempty"` // choice 枚举
	Description string   `json:"description,omitempty"`
}

// DecodeParamDecls parses the stored Params body; empty/invalid → nil.
func DecodeParamDecls(raw datatypes.JSON) []ParamDecl {
	var decls []ParamDecl
	if len(raw) == 0 {
		return nil
	}
	_ = json.Unmarshal(raw, &decls)
	return decls
}

func (Pipeline) TableName() string { return "pipelines" }

// ConcurrencyPolicy* enumerate the O-41 same-pipeline trigger strategies.
const (
	ConcurrencyAllow  = "allow"
	ConcurrencyQueue  = "queue"
	ConcurrencyForbid = "forbid"
)

// PipelineEnvType* enumerate the pipeline environment scopes. The values
// equal targetmodels.EnvType* so a pipeline and its targets compare directly.
const (
	PipelineEnvTypeKubernetes = "kubernetes"
	PipelineEnvTypeVM         = "vm"
)

// ValidPipelineEnvType reports whether s is a pipeline environment scope.
func ValidPipelineEnvType(s string) bool {
	return s == PipelineEnvTypeKubernetes || s == PipelineEnvTypeVM
}
