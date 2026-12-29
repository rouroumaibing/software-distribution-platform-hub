package service

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// ErrNoOnlineTarget is returned by Trigger when no reachable online target
// exists. It is a client-fixable precondition (register/bring a target online),
// so it maps to 409 Conflict rather than 500 Internal Server Error.
var ErrNoOnlineTarget = common.DomainError(
	common.KindTarget, http.StatusConflict, 1, "no online target available to run this pipeline",
)

// DispatchJobStore is the narrow persistence surface the run service needs for
// the durable dispatch queue. Declared as an interface (rather than depending
// on the concrete *repository.DispatchJobRepository) so callers and tests can
// substitute a fake without a live Postgres.
type DispatchJobStore interface {
	Create(*models.DispatchJob) error
	GetByID(id uuid.UUID) (*models.DispatchJob, error)
	MarkDispatching(id uuid.UUID) (int64, error)
	MarkFailed(id uuid.UUID, lastErr string, nextRetryAt time.Time) error
	MarkDead(id uuid.UUID, lastErr string) error
	// LatestByRun returns the most recently created dispatch job for a run,
	// used by Redispatch to copy the last payload for a retry.
	LatestByRun(pipelineRunID uuid.UUID) (*models.DispatchJob, error)
	// MarkCompleted retires a finished execution segment while keeping its
	// pod ref for cleanup.
	MarkCompleted(id uuid.UUID) error
	// ListActiveApplyByRun is the one-segment-per-run guard used by the
	// orchestrator before enqueuing a resume segment.
	ListActiveApplyByRun(pipelineRunID uuid.UUID) ([]models.DispatchJob, error)
	// ReleaseHeld flips a held (O-41 queued) job back to pending so the
	// sweeper/drain delivers it once the run is promoted. Returns rows affected.
	ReleaseHeld(pipelineRunID uuid.UUID) (int64, error)
}

// PipelineRunStore is the persistence surface over pipeline_runs. Declared as
// an interface so tests can substitute an in-memory fake without Postgres.
type PipelineRunStore interface {
	Create(*models.PipelineRun) error
	GetByID(id uuid.UUID) (*models.PipelineRun, error)
	Update(*models.PipelineRun) error
	GetByCRNameTarget(crName string, targetID uuid.UUID) (*models.PipelineRun, error)
	FindByPipelineID(pipelineID uuid.UUID, p common.Pagination) ([]models.PipelineRun, int64, error)
	// FindAll 的过滤器见 repository.RunFilter（phase / componentID / createdAfter /
	// triggeredBy 零值 = 不过滤；orgIDs 三态；assignee="me" + subject 走审批谓词）。
	// 返回 RunListRow：run + 所属 pipeline / component / service / org 名。
	FindAll(p common.Pagination, f repository.RunFilter) ([]repository.RunListRow, int64, error)
	// FacetComponents 按同一过滤器取去重的组件集合（运行中心「组件」下拉），
	// 忽略 f.ComponentID。
	FacetComponents(f repository.RunFilter) ([]repository.ComponentFacet, error)
	// FindTimedOut returns non-terminal runs whose timeout has elapsed as of
	// now (O-39): COALESCE(start_time, created_at) + effective_timeout has
	// passed, where effective_timeout = timeout_seconds when > 0 and
	// defaultTimeout when timeout_seconds = 0 (hub#105: "no limit" is not a
	// supportable state in the exec model — a run whose container dies would
	// otherwise hold Running forever). Used by SweepRunTimeouts.
	FindTimedOut(now time.Time, defaultTimeout time.Duration) ([]models.PipelineRun, error)
	// CountActiveByPipeline counts runs of a pipeline in any of the given
	// phases (empty phases → 0). Used by the O-41 concurrency guard.
	CountActiveByPipeline(pipelineID uuid.UUID, phases []string) (int64, error)
	// FindQueued returns PendingQueue runs (O-41), oldest first, for the
	// background promoter to wake up as capacity frees.
	FindQueued(limit int) ([]models.PipelineRun, error)
}

// TaskRunStore is the persistence surface over task_runs.
type TaskRunStore interface {
	Upsert(*models.TaskRun) error
	SaveStatus(runID uuid.UUID, ts runnerapi.TaskRunStatusSummary) error
	GetByRunAndTaskName(runID uuid.UUID, taskName string) (*models.TaskRun, error)
	ListByPipelineRunID(runID uuid.UUID) ([]models.TaskRun, error)
	// ListAttempts returns the archived generations of one task row, oldest
	// first; ArchiveAttempt snapshots a live row before a rerun resets it.
	ListAttempts(taskRunID uuid.UUID) ([]models.TaskRunAttempt, error)
	ArchiveAttempt(tr *models.TaskRun, dispatchJobID, operator string) error
}

// taskCancelStore is the optional cancel surface over task rows. Cancel
// discovers it by type assertion so test doubles that only need the read
// side keep compiling; the real repository implements it.
type taskCancelStore interface {
	CancelActive(runID uuid.UUID, operator string) (int64, error)
}

// PipelineDefStore reads the pipeline definition (version + component).
type PipelineDefStore interface {
	GetByID(id uuid.UUID) (*pipelinemodels.Pipeline, error)
}

// StageStore lists a pipeline's stages in sequence order.
type StageStore interface {
	ListByPipelineID(pipelineID uuid.UUID) ([]pipelinemodels.PipelineStage, error)
}

// TaskTemplateStore lists a stage's task templates.
type TaskTemplateStore interface {
	ListByStageID(stageID uuid.UUID) ([]pipelinemodels.PipelineTaskTemplate, error)
	ListByPipelineID(pipelineID uuid.UUID) (map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate, error)
	// ListAll backs the P1 global key-scope bridge (runner-auth.md §4).
	ListAll() ([]pipelinemodels.PipelineTaskTemplate, error)
}

// TargetStore resolves targets by id / lists online ones.
type TargetStore interface {
	Get(id uuid.UUID) (*targetmodels.Target, error)
	List(p common.Pagination) ([]targetmodels.Target, int64, error)
}

// LogStore persists streamed log chunks for later retrieval by the G2
// log-read endpoint. Declared as an interface so tests can substitute a fake
// without a live Postgres.
type LogStore interface {
	Append(*models.TaskRunLog) error
	ListByRunTask(runID uuid.UUID, taskName string, p common.Pagination) ([]models.TaskRunLog, int64, error)
	// ListRunTail feeds the run-level SSE cursor (ui-12 §5.5)：run 全任务的
	// created_at 游标增量。Tests 用不上的 fake 只需返回空。
	ListRunTail(runID uuid.UUID, since time.Time, limit int) ([]models.TaskRunLog, error)
}

// PipelineApprovalStore is the persistence surface over pipeline_approvals
// (DATA-MODEL §7.4). The hub records the audit trail + self-review gate here;
// the runner still owns the DAG pause.
type PipelineApprovalStore interface {
	Create(*models.PipelineApproval) error
	GetByRunAndTask(runID, taskRunID uuid.UUID) (*models.PipelineApproval, error)
	Update(*models.PipelineApproval) error
	ListByRun(runID uuid.UUID) ([]models.PipelineApproval, error)
	// ListPending feeds the approval-timeout sweeper (B-11 审批超时).
	ListPending(limit int) ([]models.PipelineApproval, error)
	// ListCenter serves the approval center's three views (ui-12 §5.1).
	ListCenter(view, subject string, limit int) ([]models.PipelineApproval, error)
}

// terminalRunPhases is the absorbing set for status reflux: once a run sits in
// one of these phases no further frame may rewrite its row.
var terminalRunPhases = []string{
	string(runnerapi.PipelineRunSucceeded),
	string(runnerapi.PipelineRunFailed),
	string(runnerapi.PipelineRunCancelled),
}

// statusFrameStore is the optional capability that writes status reflux
// through a phase-guarded UPDATE (terminal phases absorbing). Stores without
// it fall back to the snapshot-then-save write.
type statusFrameStore interface {
	ApplyStatusFrame(id uuid.UUID, phase runnerapi.PipelineRunPhase, message string, startTime, completionTime *time.Time, terminalPhases []string) (int64, error)
}

// phaseCASStore is the optional capability for compare-and-swap phase
// transitions (reaper, promoter, cancel, redispatch). Stores without it fall
// back to the snapshot-then-save write.
type phaseCASStore interface {
	TransitionPhase(id uuid.UUID, fromPhases []string, phase runnerapi.PipelineRunPhase, message string, completionTime *time.Time) (int64, error)
}

// quotaTxStore is the optional capability for the transactional trigger path:
// the O-41 quota decision, the run row and its seeded task/approval rows
// commit atomically under the pipeline row lock. Stores without it fall back
// to the sequential resolve-then-insert path.
type quotaTxStore interface {
	CreateRunWithQuota(run *models.PipelineRun, pipelineID uuid.UUID, policy string, limit int64, activePhases []string, taskRuns []models.TaskRun, approvals []models.PipelineApproval) error
}

// approvalClaimStore is the optional capability that stamps approval
// decisions through a status='Pending' CAS. Stores without it fall back to
// the snapshot-then-save write.
type approvalClaimStore interface {
	ClaimDecision(id uuid.UUID, status, approver, comment string, decidedAt time.Time) (int64, error)
	// ReleaseAutoClaim returns a timeout-sweep claim back to Pending when the
	// reject command could not be enqueued after the claim won. The guard
	// columns make the release a no-op once a human decision owns the row.
	ReleaseAutoClaim(id uuid.UUID, autoApprover string) error
}

// ComponentMetaStore resolves a pipeline's owning component + org, used to
// denormalize org_id / component_id onto hub-side PipelineApproval rows.
type ComponentMetaStore interface {
	ResolveComponentOrg(pipelineID uuid.UUID) (componentID, orgID uuid.UUID, err error)
}

// EnvironmentMetaStore resolves the environment a run binds to.
//
// GetEnvironment is the primary path (hub#117): the trigger names an
// environment and the run reads everything it needs from that row —
// the namespace, the access channel (kubeconfig | ssh) and the owning
// component. A missing environment is a caller error, surfaced as ok=false.
//
// UniqueByComponentTargetNamespace is the legacy path for triggers that still
// name a target (deprecated TargetID / TargetIDs): it maps the trigger-time
// (component, target, namespace) triple to the single matching environment.
// ok=false = absent or ambiguous — the run row stays environment-less
// (fail-open; ui-12 §5.1 环境覆盖档的执行前提：run 行反规范化 environment_id).
type EnvironmentMetaStore interface {
	GetEnvironment(id uuid.UUID) (EnvironmentBinding, bool)
	// TargetOfEnvironment returns the target the environment was created
	// against. PR-1 bridge (hub#117): run rows still route dispatch and
	// status by target_id until PR-2 retires the targets table.
	TargetOfEnvironment(id uuid.UUID) (targetID uuid.UUID, ok bool)
	UniqueByComponentTargetNamespace(componentID, targetID uuid.UUID, namespace string) (envID uuid.UUID, ok bool)
}

// EnvironmentBinding is the minimal projection of an environment row the run
// service needs. Kept as a local type so run does not import
// internal/environment (wire-boundary: run owns only its own models).
type EnvironmentBinding struct {
	ID          uuid.UUID
	ComponentID uuid.UUID
	Namespace   string
	// Access is the live target-access channel: kubeconfig | ssh.
	Access string
}

// ConfigPinner resolves the component_env_configs version a run should pin at
// trigger time. ok=false = the environment has no config document yet, and
// the run is created without a pin. LatestConfig is the rerun-with-latest
// path: it returns the environment's current config version so a rerun can
// re-pin the run to it (the spec itself is rebuilt through VarSource, which
// reads the same latest version).
type ConfigPinner interface {
	PinConfig(componentID, environmentID uuid.UUID) (snapshotID uuid.UUID, ok bool)
	LatestConfig(componentID, environmentID uuid.UUID) (snapshotID uuid.UUID, ok bool)
}
