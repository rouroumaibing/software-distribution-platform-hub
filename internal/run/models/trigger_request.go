package models

import (
	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// TriggerRequest is the JSON body of POST /pipelines/:pipelineId/runs. It
// carries the trigger-time inputs that aren't derivable from the pipeline
// definition itself: which target(s) to run on, the git source/ref to check
// out, pipeline params, and who triggered it.
type TriggerRequest struct {
	// TargetID overrides target selection. If nil/empty, the hub picks the
	// first online target. Ignored when TargetIDs is set.
	TargetID *uuid.UUID `json:"targetId,omitempty" swaggertype:"string,format:uuid"`

	// TargetIDs fans the trigger out to multiple environments: one independent
	// PipelineRun is created per listed target (each keeps the 1:1 run↔target
	// invariant). Targets only need to EXIST, not be online — the durable
	// dispatch queue delivers each run once its Runner reconnects.
	// When set, TargetID is ignored.
	TargetIDs []uuid.UUID `json:"targetIds,omitempty" swaggertype:"array,string,format:uuid"`

	// TargetNamespace is the K8s namespace the runner creates Jobs in.
	// Defaults to "default" when empty.
	TargetNamespace string `json:"targetNamespace,omitempty"`

	// RepoURL/RepoRef/RepoPath describe the source checkout for script tasks.
	// The hub resolves Ref to a concrete commit SHA at trigger time.
	RepoURL  string `json:"repoUrl,omitempty"`
	RepoRef  string `json:"repoRef,omitempty"`
	RepoPath string `json:"repoPath,omitempty"`

	// Params are substituted into task command/args/env by the runner.
	Params []runnerapi.Param `json:"params,omitempty" swaggertype:"array,object"`

	// CommitSHA records the resolved commit for audit display.
	CommitSHA string `json:"commitSha,omitempty"`

	// TimeoutSeconds bounds the whole run (O-39 运行治理): the hub's
	// SweepRunTimeouts fails the run with PipelineRunTimeout once
	// COALESCE(start_time, created_at) + this many seconds has passed and
	// the run is still non-terminal. 0 (default) = use the platform default
	// (RUN_DEFAULT_TIMEOUT, 1h when unset) — zero never means "unbounded".
	TimeoutSeconds int64 `json:"timeoutSeconds,omitempty"`

	// TriggeredBy is the hub-side user/system identity starting the run.
	// 展示列：手动触发时 hub 会用 preferred_username 覆盖（见 TriggeredByName），
	// 脚本/curl 直传的值仅作展示兜底 —— 身份判定不读它。
	TriggeredBy string `json:"triggeredBy,omitempty"`

	// TriggeredBySub is the authenticated identity snapshot (token sub), stamped
	// by the hub handler from the auth context, or the svc: service principal by
	// the trigger service. json:"-": never accepted from the request body —
	// identity comes only from the authentication layer
	// (plans/INITIATED-BY-ME-2026-12-09.md §3 公理 1).
	TriggeredBySub string `json:"-"`

	// TriggeredByName is the display-name snapshot (preferred_username) stamped
	// alongside TriggeredBySub by the hub handler; empty when the token carries
	// none. json:"-" for the same reason.
	TriggeredByName string `json:"-"`

	// TriggerSource is the invocation channel: manual | cron | webhook | event.
	// Not client-settable (json:"-") — the handler stamps "manual"; the
	// trigger service stamps its own channel (ui-12 §4.3 运行列表触发方式列).
	TriggerSource string `json:"-"`
}
