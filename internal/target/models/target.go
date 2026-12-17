package models

import (
	"time"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// Target is an entry in the multi-vendor, multi-region target registry;
// a matching runner Agent connects back to the hub for each row here.
// EnvType discriminates kubernetes clusters from vm hosts (§9.5/§9.7).
type Target struct {
	common.BaseNoSoftDelete
	Name    string `gorm:"size:128;not null;uniqueIndex" json:"name"`
	Vendor  string `gorm:"size:64;not null" json:"vendor"`
	Region  string `gorm:"size:64;not null" json:"region"`
	EnvType string `gorm:"size:16;not null;default:kubernetes" json:"envType"`
	Status  string `gorm:"size:32;not null;default:offline" json:"status"`

	AgentVersion string `gorm:"size:32" json:"agentVersion,omitempty"`
	// AgentOS / AgentArch / AgentGoVersion 是 runner 身份帧（agent_info）上报的
	// 运行事实：探测自 runner 二进制的 runtime.GOOS / runtime.GOARCH /
	// runtime.Version。事实由 agent 上报、console 只读展示，不接受用户配置——
	// 空值表示尚未收到身份帧（runner 从未上线或旧版本 runner）。
	AgentOS         string     `gorm:"size:16" json:"agentOs,omitempty"`
	AgentArch       string     `gorm:"size:16" json:"agentArch,omitempty"`
	AgentGoVersion  string     `gorm:"size:32" json:"agentGoVersion,omitempty"`
	LastHeartbeatAt *time.Time `json:"lastHeartbeatAt,omitempty"`

	// EnrollToken is the group-level bootstrap token returned by
	// POST /targets/:id/enroll-token (RUNNER-IDENTITY-1N-2026-12-16 §3):
	// consumable repeatedly within its TTL window, each consumption enrolling
	// one runner instance (targets.runner_instances). It is never serialized
	// to the client and is revocable via the console revoke endpoint.
	EnrollToken         *string    `gorm:"size:128" json:"-"`
	EnrollTokenExpireAt *time.Time `json:"-"`

	// Runner credentials moved to runner_instances (1:N): each enrolled
	// instance owns its per-instance credential + rotation grace column there.
	// A target row no longer carries a credential of its own.

	// AccessMode is how the hub/console manages this target (O-40, F2.1 统一
	// 纳管面). agent = 经 Runner Agent 反向连接（默认，兼容既有通道）；
	// kubeconfig / ssh = 经 credentialRef 引用的凭据直连，Agent 不在场。
	// agent 路径对 AccessMode 透明：agent_op.go 只认 agent，不读该字段。
	AccessMode string `gorm:"size:16;not null;default:agent" json:"accessMode"`

	// CredentialRef points at the external credential backing a non-agent
	// target (kubeconfig/ssh). Agents leave it nil. It is an opaque reference
	// (e.g. a credentials-service id); existence is validated upstream when
	// the credential store lands — here we only require it non-empty for
	// kubeconfig/ssh modes.
	CredentialRef *string `gorm:"size:255" json:"credentialRef,omitempty"`
}

func (Target) TableName() string { return "targets" }

const (
	TargetStatusOnline  = "online"
	TargetStatusOffline = "offline"

	// EnvType* enumerate the target environment kinds (kubernetes | vm).
	EnvTypeKubernetes = "kubernetes"
	EnvTypeVM         = "vm"

	// AccessMode* enumerate the O-40 target management channels.
	TargetAccessModeAgent      = "agent"
	TargetAccessModeKubeconfig = "kubeconfig"
	TargetAccessModeSSH        = "ssh"
)
