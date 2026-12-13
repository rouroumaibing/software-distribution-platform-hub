package models

import (
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// Permission is one of the atomic actions a Role can grant.
const (
	PermissionView              = "view"
	PermissionEdit              = "edit"
	PermissionCreate            = "create"
	PermissionDelete            = "delete"
	PermissionManagePermissions = "manage_permissions"
)

// §7 action vocabulary: service:resource:action, three colon-separated
// segments (Huawei/GCP/Azure IAM convention). The service segment names the
// owning service (component, pipeline, console, iam, ...); the resource
// segment names the entity inside it; the action segment is a constrained
// verb. These are what the enforcement middleware actually checks as of P3,
// and what component_roles / platform_roles seed (see
// cmd/hub/conf/09_rbac_multiorg.sql). V1 Role permissions
// (view/edit/create/delete/manage_permissions) are retained only for legacy
// bindings during the migration window.
//
// Granted actions may carry segment-level wildcards ("component:component:*",
// "*:*:*") — see MatchAction; wildcards are matched at authorization time and
// never materialized into concrete rows.
const (
	ActionComponentRead    = "component:component:read"
	ActionComponentUpdate  = "component:component:update"
	ActionComponentDelete  = "component:component:delete"
	ActionComponentCreate  = "component:component:create"
	ActionComponentManage  = "component:component:manage"
	ActionPipelineRead     = "pipeline:pipeline:read"
	ActionPipelineTrigger  = "pipeline:pipeline:trigger"
	ActionPipelineCreate   = "pipeline:pipeline:create"
	ActionPipelineUpdate   = "pipeline:pipeline:update"
	ActionPipelineDelete   = "pipeline:pipeline:delete"
	ActionApprovalApprove  = "pipeline:approval:approve" // 审批决策发生在 pipeline run 任务上
	ActionConfigRead       = "config:config:read"
	ActionConfigUpdate     = "config:config:update"
	ActionArtifactRead     = "artifact:artifact:read"
	ActionArtifactDownload = "artifact:artifact:download"

	ActionPageOverviewView    = "console:overview:view"
	ActionPageServicetreeView = "console:servicetree:view"
	ActionPageSettingsView    = "console:settings:view"
	ActionOrgManage           = "org:org:manage"
	ActionUserManage          = "iam:user:manage"
	ActionOpsManage           = "ops:ops:manage"                 // 平台接入运维（目标/自升级审批等）
	ActionEnvironmentCreate   = "environment:environment:create" // 平台级环境接入（尚未接线，预留）
)

// MatchAction reports whether a granted action satisfies a requested
// permission point. Both sides are service:resource:action triples; a granted
// segment may be `*` (matches any value), and the bare granted string "*"
// grants everything. Authorization-time matching only — callers must never
// expand wildcards into stored rows. Built-in roles never carry wildcards
// (their action sets are enumerated explicitly); a custom role MAY be granted
// a scoped wildcard (e.g. "component:component:*") on purpose.
func MatchAction(granted, requested string) bool {
	if granted == "*" {
		return true
	}
	gs := strings.Split(granted, ":")
	rs := strings.Split(requested, ":")
	if len(gs) != len(rs) {
		return false
	}
	for i, g := range gs {
		if g != "*" && g != rs[i] {
			return false
		}
	}
	return true
}

// Role is either a system-wide built-in (OrgID == nil: Viewer/Editor/Admin)
// or an org-defined custom role. Managed via seed data / migration, not a
// full CRUD API — the console only lists them for the permission picker.
type Role struct {
	ID          uuid.UUID      `gorm:"type:uuid;primaryKey;default:gen_random_uuid()" json:"id"`
	OrgID       *uuid.UUID     `gorm:"type:uuid" json:"orgId,omitempty"`
	Name        string         `gorm:"size:64;not null" json:"name"`
	Permissions datatypes.JSON `gorm:"not null;default:'[]'" json:"permissions"`
	IsSystem    bool           `gorm:"not null;default:false" json:"isSystem"`
	CreatedAt   time.Time      `json:"createdAt"`
}

func (Role) TableName() string { return "roles" }
