package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// errAgentOpTransition is returned when a Runner reports a status the ledger
// does not allow (rewind, or a write after a terminal state). 409 keeps the
// audit trail trustworthy: a once-succeeded op must never turn into failed.
var errAgentOpTransition = common.NewAPIError(common.KindTarget, http.StatusConflict, 91, "Agent Op State Conflict")

// AgentOpStore is the narrow persistence surface for agent operations. The
// repo convention that keeps this service unit-testable without Postgres;
// *repository.AgentOpRepository satisfies it implicitly.
type AgentOpStore interface {
	Create(*models.AgentOp) error
	GetByID(id uuid.UUID) (*models.AgentOp, error)
	ListByTarget(targetID uuid.UUID, p common.Pagination) ([]models.AgentOp, int64, error)
	// Lifecycle / streaming surface (2026-09-23 第十八批 §16.5).
	UpdateStatus(id uuid.UUID, from, to, message string) error
	AppendLog(opID uuid.UUID, stream, chunk string) (*models.AgentOpLog, error)
	ListLogs(opID uuid.UUID) ([]models.AgentOpLog, error)
	ListQueuedByTarget(targetID uuid.UUID) ([]models.AgentOp, error)
	// Upgrade/install reconciliation lookups (INSTALL-UPGRADE-EXECUTOR-DESIGN §4.2).
	ListByTargetStatusType(targetID uuid.UUID, status, opType string) ([]models.AgentOp, error)
	ListByStatus(status string) ([]models.AgentOp, error)
	ListTargetsWithRunningUpgrades() ([]uuid.UUID, error)
	// MarkDispatched is the claim occupancy CAS (queued→dispatched); the
	// returned count is 0 when another claim caller won the row.
	MarkDispatched(id uuid.UUID) (int64, error)
}

// OpNotifier signals a target's Runner that claimable work (queued exec /
// upgrade ops) is waiting — the agent-op counterpart of the run service's
// notify shim (coordination-design §2.6 目标态): the WS frame carries no
// payload, the Runner answers with an immediate claim round, and delivery
// itself goes through the HTTP pull track (ClaimForTarget). A lost signal is
// harmless by design — the claim poller recovers within one interval.
// Implemented by gateway.HubServer.NotifyJobs.
type OpNotifier interface {
	NotifyJobs(ctx context.Context, targetID uuid.UUID) error
}

// OpPayloadAssembler builds the wire payload for one queued op at claim time
// (env namespace, decrypted kubeconfig credential for kubeconfig-access envs).
// Implemented by the main.go wiring; an assembly failure leaves the op queued
// (the ledger row is the audit trail — never fabricate a Runner report).
type OpPayloadAssembler interface {
	BuildPayload(op *models.AgentOp) ([]byte, error)
}

// OnlineProbe reports a target's liveness and its runner's self-reported
// version (agent_info frame, RUNNER-REFLUX-SPEC §5): the queued-timeout sweep
// needs both to tell "target offline, op waits for the reconnect drain (by
// design)" apart from "target online but the runner never claims". The probe
// only observes facts — no version inference, no capability constants.
type OnlineProbe func(targetID uuid.UUID) (online bool, runnerVersion string)

// ClaimedAgentOp is one op handed to a Runner via the HTTP claim endpoint.
type ClaimedAgentOp struct {
	OpID    uuid.UUID       `json:"op_id"`
	Payload json.RawMessage `json:"payload"`
}

// AgentOpService records hub-issued agent operations and drives their
// lifecycle: the hub validates + records + notifies (§9.9 编排语义：hub 承担
// 编排，runner 承担执行 — hub 无 client-go)。投递走 notify + claim 双轨：
// WS 只发轻量「有活」通知，载荷经 HTTP claim 从共享库直取。
type AgentOpService struct {
	repo      AgentOpStore
	notifier  OpNotifier
	assembler OpPayloadAssembler
	probe     OnlineProbe
	stream    *OpStream
}

func NewAgentOpService(repo AgentOpStore) *AgentOpService {
	return &AgentOpService{repo: repo}
}

// SetNotifier wires the gateway notify hook (optional — unit tests run
// notifier-less and ops stay queued until the Runner's claim poll).
func (s *AgentOpService) SetNotifier(n OpNotifier) { s.notifier = n }

// SetPayloadAssembler wires the claim-time payload builder (optional — nil
// means ClaimForTarget hands out nothing and ops stay queued).
func (s *AgentOpService) SetPayloadAssembler(a OpPayloadAssembler) { s.assembler = a }

// SetOnlineProbe wires the target-liveness callback (optional — nil means
// SweepQueuedTimeouts skips every row: no probe, no verdict).
func (s *AgentOpService) SetOnlineProbe(p OnlineProbe) { s.probe = p }

// SetStream wires the SSE fan-out hub (optional — nil simply skips publishing).
func (s *AgentOpService) SetStream(st *OpStream) { s.stream = st }

// Create validates and persists an operation, then signals the target's
// Runner. Op type is the only caller-controlled enum; status starts at
// queued for exec/install, but upgrade is gated behind human approval (B4):
// it starts at pending_approval and only reaches queued after ApproveUpgrade.
// The op is delivered by the Runner's claim round (poll or notify-triggered),
// so a signal failure is NOT a request failure: the 202 handle stands and the
// claim poll picks the op up within one interval.
func (s *AgentOpService) Create(op *models.AgentOp) error {
	if !models.IsValidAgentOpType(op.OpType) {
		return common.ErrBadRequest.WithError(fmt.Errorf("unknown agent op type %q", op.OpType))
	}
	if op.TargetID == uuid.Nil {
		return common.ErrBadRequest.WithError(fmt.Errorf("agent op requires a target"))
	}
	if op.OpType == models.AgentOpUpgrade {
		// 高危自升级：先入审批闸，批准后才进入可派发状态（B4）。
		op.Status = models.AgentOpPendingApproval
	} else {
		op.Status = models.AgentOpQueued
	}
	if err := s.repo.Create(op); err != nil {
		return err
	}
	if op.Status == models.AgentOpQueued && op.OpType == models.AgentOpExec {
		// 仅立即可领取的 exec 触发通知；install 靠 enroll 对账（§9.9），
		// upgrade 靠审批后的通知（ApproveUpgrade）。
		s.notifyAvailable(op.TargetID)
	}
	return nil
}

// notifyAvailable best-effort signals the target's Runner that claimable ops
// are waiting. Only exec/upgrade are claimable; a no-conn replica skips the
// WS write entirely (the claim poller is the correctness path, the signal
// only buys latency).
func (s *AgentOpService) notifyAvailable(targetID uuid.UUID) {
	if s.notifier == nil {
		return
	}
	if err := s.notifier.NotifyJobs(context.Background(), targetID); err != nil {
		applog.Infof("agentop: notify signal skipped for target %s (claim poll recovers): %v", targetID, err)
	}
}

// ClaimForTarget hands every queued exec/upgrade op of a target to the caller
// (Runner pull path — the AUTHORITATIVE delivery route, coordination-design
// §2.6). Each op is claimed with a queued→dispatched CAS so concurrent claim
// callers collapse to a single delivery; a payload that cannot be assembled
// (dangling env / credential) stays queued and is re-listed by later claim
// rounds — the ledger row is the audit trail, never a fabricated Runner
// report. install is not claimable: it completes by enroll 对账 (§9.9).
func (s *AgentOpService) ClaimForTarget(_ context.Context, targetID uuid.UUID) ([]ClaimedAgentOp, error) {
	if s.assembler == nil {
		return nil, nil
	}
	ops, err := s.repo.ListQueuedByTarget(targetID)
	if err != nil {
		return nil, err
	}
	var claimed []ClaimedAgentOp
	for i := range ops {
		op := &ops[i]
		payload, err := s.assembler.BuildPayload(op)
		if err != nil {
			applog.Warnf("agentop: payload assembly failed for op %s (%s): %v — op stays queued", op.ID, op.OpType, err)
			continue
		}
		affected, err := s.repo.MarkDispatched(op.ID)
		if err != nil {
			return claimed, err
		}
		if affected == 0 {
			continue // claimed by another claim caller
		}
		claimed = append(claimed, ClaimedAgentOp{OpID: op.ID, Payload: json.RawMessage(payload)})
	}
	return claimed, nil
}

// SweepDispatchTimeouts fails claimed-but-never-confirmed ops (coordination
// 2026-12-10 claim 切换）：claim 响应丢失或 Runner 领取后立刻死掉时，op 停在
// dispatched 无人推进 —— 与 dispatch_jobs 的 lost-delivery reaper 同型，超时
// 一律判 failed 留痕，由发起方重新发起。Runner 在领取后 1s 内上报 running，
// 正常窗口极小。
func (s *AgentOpService) SweepDispatchTimeouts(ctx context.Context, maxAge time.Duration) error {
	ops, err := s.repo.ListByStatus(models.AgentOpDispatched)
	if err != nil {
		return err
	}
	for i := range ops {
		if time.Since(ops[i].UpdatedAt) <= maxAge {
			continue
		}
		if err := s.repo.UpdateStatus(ops[i].ID, models.AgentOpDispatched,
			models.AgentOpFailed, "dispatch timeout: claim handoff never confirmed within "+maxAge.String()); err != nil {
			applog.Infof("agentop: dispatch timeout sweep failed for op %s: %v", ops[i].ID, err)
		}
	}
	return nil
}

// SweepQueuedTimeouts fails claimable ops that sat queued past maxAge while
// their target was ONLINE (coordination-design §2.6 claim 轨的兜底)：a live
// runner picks up claimable work within one claim poll, so still-queued past
// the window means the runner never claims — an old runner without the
// agent_op claim route, or a broken pull track. The row fails explicitly with
// the runner's reported version in the message instead of hanging forever.
// Offline targets are skipped: their ops wait for the reconnect drain by
// design (ListQueuedByTarget is re-listed on every claim round). install ops
// are excluded — they close by enroll 对账, not delivery (§9.9). The probe
// observes facts only; a rolling-upgrade mixed window (new hub up, old runner
// pods still rolling) self-heals because the moment the new runner claims,
// the op leaves queued and the sweep never sees it again.
func (s *AgentOpService) SweepQueuedTimeouts(ctx context.Context, maxAge time.Duration) error {
	ops, err := s.repo.ListByStatus(models.AgentOpQueued)
	if err != nil {
		return err
	}
	for i := range ops {
		op := &ops[i]
		if op.OpType != models.AgentOpExec && op.OpType != models.AgentOpUpgrade {
			continue
		}
		if time.Since(op.UpdatedAt) <= maxAge {
			continue
		}
		if s.probe == nil {
			continue
		}
		online, version := s.probe(op.TargetID)
		if !online {
			continue
		}
		if version == "" {
			version = "version unknown"
		}
		msg := fmt.Sprintf("claim timeout: target online (runner %s) but op queued %s — runner may not support claim delivery; verify runner version",
			version, maxAge.String())
		if err := s.repo.UpdateStatus(op.ID, models.AgentOpQueued, models.AgentOpFailed, msg); err != nil {
			applog.Infof("agentop: queued timeout sweep failed for op %s: %v", op.ID, err)
		}
	}
	return nil
}

// ApproveUpgrade releases a gated upgrade op: pending_approval → queued, then
// dispatched to the live Runner. Only ops in pending_approval may be approved;
// anything else is a 409 (the op has already moved on or was never gated).
func (s *AgentOpService) ApproveUpgrade(opID uuid.UUID, approver string) error {
	op, err := s.repo.GetByID(opID)
	if err != nil {
		return err
	}
	if op.Status != models.AgentOpPendingApproval {
		return common.NewAPIError(common.KindTarget, http.StatusConflict, 92,
			"Agent Op Not Pending Approval").WithError(
			fmt.Errorf("op %s 状态为 %s，非待审批", opID, op.Status))
	}
	msg := "approved"
	if approver != "" {
		msg = "approved by " + approver
	}
	if err := s.repo.UpdateStatus(op.ID, models.AgentOpPendingApproval, models.AgentOpQueued, msg); err != nil {
		return err
	}
	op.Status = models.AgentOpQueued
	s.notifyAvailable(op.TargetID) // queued upgrade 可被 claim（通知只买延迟）
	return nil
}

// RejectUpgrade closes a gated upgrade op without dispatching it:
// pending_approval → failed. The reason (if any) is stamped onto the ledger
// row so the rejection is auditable.
func (s *AgentOpService) RejectUpgrade(opID uuid.UUID, reason, rejector string) error {
	op, err := s.repo.GetByID(opID)
	if err != nil {
		return err
	}
	if op.Status != models.AgentOpPendingApproval {
		return common.NewAPIError(common.KindTarget, http.StatusConflict, 92,
			"Agent Op Not Pending Approval").WithError(
			fmt.Errorf("op %s 状态为 %s，非待审批", opID, op.Status))
	}
	msg := "rejected"
	if rejector != "" {
		msg = "rejected by " + rejector
	}
	if reason != "" {
		msg += ": " + reason
	}
	return s.repo.UpdateStatus(op.ID, models.AgentOpPendingApproval, models.AgentOpFailed, msg)
}

// SweepApprovalTimeouts auto-rejects upgrade ops stranded in pending_approval
// longer than maxAge (B-11 审批超时语义复用）：无人审批的高危自升级不应无限
// 悬挂，也不应静默放行 —— 一律判 failed 并留痕。CreatedAt 即入闸时刻。
func (s *AgentOpService) SweepApprovalTimeouts(ctx context.Context, maxAge time.Duration) error {
	ops, err := s.repo.ListByStatus(models.AgentOpPendingApproval)
	if err != nil {
		return err
	}
	for i := range ops {
		if time.Since(ops[i].CreatedAt) <= maxAge {
			continue
		}
		if err := s.repo.UpdateStatus(ops[i].ID, models.AgentOpPendingApproval,
			models.AgentOpFailed, "approval timeout after "+maxAge.String()); err != nil {
			applog.Infof("agentop: approval timeout sweep failed for op %s: %v", ops[i].ID, err)
		}
	}
	return nil
}

// ReconcileInstall closes queued install ops by enrollment evidence
// (INSTALL-UPGRADE-EXECUTOR-DESIGN §2.2): a runner connecting for a target
// that has a pending install op IS the installation succeeding — the
// chicken-and-egg op (install needs the runner; the runner IS the executor)
// resolves the moment the freshly installed runner completes its first
// handshake. Called from the gateway connect hook.
func (s *AgentOpService) ReconcileInstall(targetID uuid.UUID) error {
	ops, err := s.repo.ListByTargetStatusType(targetID, models.AgentOpQueued, models.AgentOpInstall)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if _, err := s.ApplyStatus(context.Background(), op.ID, models.AgentOpSucceeded,
			"installed via enrollment (runner first connection)"); err != nil {
			return err
		}
	}
	return nil
}

// SweepUpgradeTimeouts fails running upgrade ops whose target went silent
// for longer than maxAge (INSTALL-UPGRADE-EXECUTOR-DESIGN §4.2): the WS drop
// is expected during a self-upgrade, but if the upgraded runner never
// reconnects the op must reach a visible terminal state instead of hanging
// forever. running→failed is a legal transition (IsValidAgentOpTransition).
func (s *AgentOpService) SweepUpgradeTimeouts(ctx context.Context, maxAge time.Duration) error {
	targets, err := s.repo.ListTargetsWithRunningUpgrades()
	if err != nil {
		return err
	}
	for _, targetID := range targets {
		ops, err := s.repo.ListByTargetStatusType(targetID, models.AgentOpRunning, models.AgentOpUpgrade)
		if err != nil {
			return err
		}
		for _, op := range ops {
			if time.Since(op.UpdatedAt) <= maxAge {
				continue
			}
			if _, err := s.ApplyStatus(ctx, op.ID, models.AgentOpFailed,
				"upgrade timeout: runner did not reconnect within "+maxAge.String()); err != nil {
				applog.Infof("agentop: upgrade timeout sweep failed for op %s: %v", op.ID, err)
			}
		}
	}
	return nil
}

// ApplyStatus applies one Runner-reported lifecycle transition and fans the
// resulting op state out to SSE subscribers. Illegal transitions are rejected
// with 409 and never touch the row.
func (s *AgentOpService) ApplyStatus(_ context.Context, opID uuid.UUID, to, message string) (*models.AgentOp, error) {
	if !models.IsValidAgentOpStatus(to) {
		return nil, common.ErrBadRequest.WithError(fmt.Errorf("unknown agent op status %q", to))
	}
	op, err := s.repo.GetByID(opID)
	if err != nil {
		return nil, err
	}
	if !models.IsValidAgentOpTransition(op.Status, to) {
		return nil, errAgentOpTransition.WithError(
			fmt.Errorf("cannot transition op %s from %s to %s", opID, op.Status, to))
	}
	if err := s.repo.UpdateStatus(op.ID, op.Status, to, message); err != nil {
		return nil, err
	}
	op.Status = to
	op.Message = message
	s.publishOp(op)
	return op, nil
}

// AppendLog persists one streamed output chunk and fans it out to SSE
// subscribers. The op must exist (404 otherwise) so a bogus opID from a
// misbehaving Runner cannot grow orphan rows.
func (s *AgentOpService) AppendLog(_ context.Context, opID uuid.UUID, stream, chunk string) (*models.AgentOpLog, error) {
	if _, err := s.repo.GetByID(opID); err != nil {
		return nil, err
	}
	row, err := s.repo.AppendLog(opID, stream, chunk)
	if err != nil {
		return nil, err
	}
	if s.stream != nil {
		s.stream.Publish(opID, OpEvent{Kind: OpEventLog, Log: row})
	}
	return row, nil
}

// Logs returns an op's persisted chunks in arrival order (SSE replay source
// and the polling fallback's output history).
func (s *AgentOpService) Logs(opID uuid.UUID) ([]models.AgentOpLog, error) {
	if _, err := s.repo.GetByID(opID); err != nil {
		return nil, err
	}
	return s.repo.ListLogs(opID)
}

// ReconcileUpgrade closes a dispatched upgrade op by version evidence
// (INSTALL-UPGRADE-EXECUTOR-DESIGN §2.2): the WS connection drops while the
// upgrade Job replaces the runner pod — an expected, not failed, state — so
// the hub settles the ledger row on the freshly reconnected runner's
// self-reported agent_version (RUNNER-REFLUX-SPEC §5 frame). Any running
// upgrade op on this target whose Detail matches the reported version
// reaches its succeeded terminal state; mismatches stay running for the
// timeout reconciler (§4.2) to judge.
func (s *AgentOpService) ReconcileUpgrade(targetID uuid.UUID, reportedVersion string) error {
	ops, err := s.repo.ListByTargetStatusType(targetID, models.AgentOpRunning, models.AgentOpUpgrade)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if op.Detail != reportedVersion {
			continue
		}
		if _, err := s.ApplyStatus(context.Background(), op.ID, models.AgentOpSucceeded,
			"upgraded to "+reportedVersion+" (reconciled via agent_info)"); err != nil {
			return err
		}
	}
	return nil
}

func (s *AgentOpService) publishOp(op *models.AgentOp) {
	if s.stream != nil {
		s.stream.Publish(op.ID, OpEvent{Kind: OpEventStatus, Status: op})
	}
}

func (s *AgentOpService) Get(id uuid.UUID) (*models.AgentOp, error) {
	return s.repo.GetByID(id)
}

// ListByStatus returns every op (any target) in one lifecycle status — the
// platform approval-center listing and the approval-timeout sweep both read
// the full table by status.
func (s *AgentOpService) ListByStatus(status string) ([]models.AgentOp, error) {
	return s.repo.ListByStatus(status)
}

func (s *AgentOpService) ListByTarget(targetID uuid.UUID, p common.Pagination) ([]models.AgentOp, int64, error) {
	return s.repo.ListByTarget(targetID, p)
}
