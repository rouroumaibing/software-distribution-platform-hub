package executor

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// PodRef locates one launched execution Job.
type PodRef struct {
	Namespace string
	Name      string
}

func (p PodRef) String() string { return p.Namespace + "/" + p.Name }

// SSHHost is one ssh endpoint inside the target connection material.
// JSON tags are the contract with the exec container's reader (runner
// internal/execmode/conn.go) — keep both sides in sync.
type SSHHost struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	User string `json:"user"`
}

// TargetConn carries the decrypted, memory-only connection material a Job
// needs to reach its target environment. It never touches disk outside the
// task-scoped Secret the driver mounts it into.
type TargetConn struct {
	KubeConfig  []byte    // kubernetes: kubeconfig content
	SSHKey      []byte    // vm: private key material (key auth)
	SSHPassword string    // vm: password (password auth)
	SSHHosts    []SSHHost // vm: host inventory
	CA          []byte    // platform CA bundle to trust the hub callback endpoint
}

// ExecutableJob carries everything one execution round needs. Payload is the
// PipelineRun spec snapshot — the fully resolved DAG (runner spec.go) —
// so the container executes in dependency order without re-sorting.
type ExecutableJob struct {
	JobID         uuid.UUID
	PipelineRunID uuid.UUID
	TargetID      uuid.UUID
	ExecKind      runmodels.ExecKind
	Payload       json.RawMessage
	CallbackBase  string // hub https base URL the container refluxes to
	Token         string // one-shot callback token (runtoken-minted)
	Image         string
	Conn          TargetConn
}

// JobDriver is the lifecycle of one execution Job (RUNNER-INHUB design §5):
// two target kinds share the shape, differing only in the task-scoped Secret
// content and the in-container connection config.
type JobDriver interface {
	// Launch creates the Job (with its task-scoped Secret) and returns the
	// reference used for reaping and cleanup.
	Launch(ctx context.Context, job ExecutableJob) (PodRef, error)
	// Terminate deletes the Job (cancel / reap path); deleting the Job
	// cascades the task-scoped Secret via the executor's ownership label.
	Terminate(ctx context.Context, ref PodRef) error
	// Exists reports whether the execution Job still exists in the hub
	// cluster. The reaper uses it to tell a dispatched row whose Job died
	// without a callback (evicted, OOM-killed, node drained) from a long
	// running task that merely has not finished — the former is reclaimed,
	// the latter is left alone. A lookup error is returned, not folded into
	// "not found": an API outage must not reap live rows.
	Exists(ctx context.Context, ref PodRef) (bool, error)
}

// ConnResolver assembles the decrypted, in-memory connection material for a
// dispatch job's target. The implementation lives at wiring scope (hub-side
// join of target + environment access config + credentials), keeping this
// package free of storage-model coupling: the executor layer never sees
// credential stores or gorm rows.
type ConnResolver interface {
	ResolveConn(ctx context.Context, job runmodels.DispatchJob) (TargetConn, error)
}
