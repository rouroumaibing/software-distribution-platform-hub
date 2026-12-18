package models

import (
	"time"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
)

// Target is an entry in the multi-vendor, multi-region target registry. The
// hub reaches a row's cluster/host directly through the credential behind
// CredentialRef (access mode kubeconfig/ssh); no agent dials back.
// EnvType discriminates kubernetes clusters from vm hosts (§9.5/§9.7).
type Target struct {
	common.BaseNoSoftDelete
	Name    string `gorm:"size:128;not null;uniqueIndex" json:"name"`
	Vendor  string `gorm:"size:64;not null" json:"vendor"`
	Region  string `gorm:"size:64;not null" json:"region"`
	EnvType string `gorm:"size:16;not null;default:kubernetes" json:"envType"`
	Status  string `gorm:"size:32;not null;default:offline" json:"status"`

	// AgentVersion / LastHeartbeatAt record which executor build last ran on
	// this target and when (exec-callback status frames, issue #44): the
	// container self-reports its ldflags build stamp and the hub writes it
	// here via TargetRepository.RecordExecVersion. "agent" is the column's
	// historical name; the value is the exec image's SemVer.stamp. Empty
	// means "no exec has reported yet".
	AgentVersion    string     `gorm:"size:32" json:"agentVersion,omitempty"`
	LastHeartbeatAt *time.Time `json:"lastHeartbeatAt,omitempty"`

	// AgentOS / AgentArch / AgentGoVersion are legacy agent-era columns
	// (retired long-connection model, issue #38): exec Jobs carry no OS/Arch
	// identity frame, so nothing writes them. Kept for schema stability and
	// still serialized for console display of pre-retirement rows. Do not add
	// new readers.
	AgentOS        string `gorm:"size:16" json:"agentOs,omitempty"`
	AgentArch      string `gorm:"size:16" json:"agentArch,omitempty"`
	AgentGoVersion string `gorm:"size:32" json:"agentGoVersion,omitempty"`

	// EnrollToken is a legacy agent-era column (retired enroll flow, issue
	// #38). No writer remains; the column is kept for schema stability. It is
	// never serialized to the client.
	EnrollToken         *string    `gorm:"size:128" json:"-"`
	EnrollTokenExpireAt *time.Time `json:"-"`

	// AccessMode is how the hub/console manages this target (O-40, F2.1 统一
	// 纳管面). kubeconfig / ssh = 经 credentialRef 引用的凭据直连，Agent 不在场。
	// The retired agent channel must not be re-derived by omission: the column
	// carries no default and the service boundary rejects it.
	AccessMode string `gorm:"size:16;not null" json:"accessMode"`

	// CredentialRef points at the external credential backing the target
	// (kubeconfig/ssh). It is an opaque reference (e.g. a credentials-service
	// id); existence is validated upstream when the credential store lands —
	// here we only require it non-empty.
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
	TargetAccessModeKubeconfig = "kubeconfig"
	TargetAccessModeSSH        = "ssh"
)
