package service

// AgentOpService 单测：枚举守卫、target 必填、创建即 queued；§16.5 扩展 ——
// 状态流转守卫（409 / 终态不可变）、notify 信号、claim 权威投递轨、超时回收。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

type fakeAgentOpRepo struct {
	created  []*models.AgentOp
	ops      map[uuid.UUID]*models.AgentOp
	logs     map[uuid.UUID][]*models.AgentOpLog
	queued   []*models.AgentOp // returned by ListQueuedByTarget
	statuses []string          // record of UpdateStatus (from→to)
}

func newFakeAgentOpRepo() *fakeAgentOpRepo {
	return &fakeAgentOpRepo{
		ops:  map[uuid.UUID]*models.AgentOp{},
		logs: map[uuid.UUID][]*models.AgentOpLog{},
	}
}

func (f *fakeAgentOpRepo) Create(op *models.AgentOp) error {
	f.created = append(f.created, op)
	f.ops[op.ID] = op
	return nil
}

func (f *fakeAgentOpRepo) GetByID(id uuid.UUID) (*models.AgentOp, error) {
	if op, ok := f.ops[id]; ok {
		return op, nil
	}
	return nil, common.ErrNotFound.WithError(common.ErrResourceNotFound)
}

func (f *fakeAgentOpRepo) ListByTarget(uuid.UUID, common.Pagination) ([]models.AgentOp, int64, error) {
	return nil, 0, nil
}

func (f *fakeAgentOpRepo) UpdateStatus(id uuid.UUID, from, to, message string) error {
	f.statuses = append(f.statuses, from+"→"+to)
	f.ops[id].Status = to
	f.ops[id].Message = message
	return nil
}

func (f *fakeAgentOpRepo) AppendLog(opID uuid.UUID, stream, chunk string) (*models.AgentOpLog, error) {
	row := &models.AgentOpLog{OpID: opID, Seq: len(f.logs[opID]) + 1, Stream: stream, Chunk: chunk}
	f.logs[opID] = append(f.logs[opID], row)
	return row, nil
}

func (f *fakeAgentOpRepo) ListLogs(opID uuid.UUID) ([]models.AgentOpLog, error) {
	out := make([]models.AgentOpLog, 0, len(f.logs[opID]))
	for _, l := range f.logs[opID] {
		out = append(out, *l)
	}
	return out, nil
}

func (f *fakeAgentOpRepo) ListQueuedByTarget(uuid.UUID) ([]models.AgentOp, error) {
	// 镜像真实 repo 的 WHERE 语义：仅 queued 且 op_type ∈ {exec, upgrade}。
	out := make([]models.AgentOp, 0, len(f.queued))
	for _, op := range f.queued {
		if op.Status == models.AgentOpQueued &&
			(op.OpType == models.AgentOpExec || op.OpType == models.AgentOpUpgrade) {
			out = append(out, *op)
		}
	}
	return out, nil
}

// upgrade/install 对账（INSTALL-UPGRADE-EXECUTOR-DESIGN §4.2）的 fake 查询：
// 测试直接塞 byStatusType，按 (target, status, type) 过滤。
func (f *fakeAgentOpRepo) ListByTargetStatusType(targetID uuid.UUID, status, opType string) ([]models.AgentOp, error) {
	out := make([]models.AgentOp, 0)
	for _, op := range f.ops {
		if op.TargetID == targetID && op.Status == status && op.OpType == opType {
			out = append(out, *op)
		}
	}
	return out, nil
}

func (f *fakeAgentOpRepo) ListTargetsWithRunningUpgrades() ([]uuid.UUID, error) {
	seen := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	for _, op := range f.ops {
		if op.Status == models.AgentOpRunning && op.OpType == models.AgentOpUpgrade && !seen[op.TargetID] {
			seen[op.TargetID] = true
			ids = append(ids, op.TargetID)
		}
	}
	return ids, nil
}

func (f *fakeAgentOpRepo) ListByStatus(status string) ([]models.AgentOp, error) {
	out := make([]models.AgentOp, 0)
	for _, op := range f.ops {
		if op.Status == status {
			out = append(out, *op)
		}
	}
	return out, nil
}

// MarkDispatched 镜像真实 repo 的 CAS 语义：仅 queued 可占坑。
func (f *fakeAgentOpRepo) MarkDispatched(id uuid.UUID) (int64, error) {
	op, ok := f.ops[id]
	if !ok || op.Status != models.AgentOpQueued {
		return 0, nil
	}
	op.Status = models.AgentOpDispatched
	op.Message = "claimed via pull"
	return 1, nil
}

type fakeNotifier struct {
	notified []uuid.UUID
	err      error
}

func (f *fakeNotifier) NotifyJobs(_ context.Context, targetID uuid.UUID) error {
	if f.err != nil {
		return f.err
	}
	f.notified = append(f.notified, targetID)
	return nil
}

type fakeAssembler struct {
	payloads map[uuid.UUID][]byte
	errFor   map[uuid.UUID]error
	built    int
}

func (f *fakeAssembler) BuildPayload(op *models.AgentOp) ([]byte, error) {
	f.built++
	if err, ok := f.errFor[op.ID]; ok {
		return nil, err
	}
	if p, ok := f.payloads[op.ID]; ok {
		return p, nil
	}
	return json.Marshal(map[string]string{"op_id": op.ID.String()})
}

func TestAgentOpCreate_RejectsUnknownType(t *testing.T) {
	svc := NewAgentOpService(newFakeAgentOpRepo())
	err := svc.Create(&models.AgentOp{TargetID: uuid.New(), OpType: "reboot"})
	if err == nil || !strings.Contains(err.Error(), "unknown agent op type") {
		t.Fatalf("unknown type must be rejected, got %v", err)
	}
}

func TestAgentOpCreate_RequiresTarget(t *testing.T) {
	svc := NewAgentOpService(newFakeAgentOpRepo())
	err := svc.Create(&models.AgentOp{OpType: models.AgentOpInstall})
	if err == nil || !strings.Contains(err.Error(), "target") {
		t.Fatalf("missing target must be rejected, got %v", err)
	}
}

func TestAgentOpCreate_ForcesQueued(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec, Status: "running"}
	if err := svc.Create(op); err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.Status != models.AgentOpQueued {
		t.Fatalf("status must be forced to queued, got %q", op.Status)
	}
	if len(repo.created) != 1 {
		t.Fatalf("op must be persisted once, got %d", len(repo.created))
	}
}

// B4：upgrade op 创建即入审批闸（pending_approval），不进入 claim 候选——
// 高危自升级必须人工批准后才进 queued。
func TestAgentOpCreate_UpgradeGatedPendingApproval(t *testing.T) {
	notif := &fakeNotifier{}
	svc := NewAgentOpService(newFakeAgentOpRepo())
	svc.SetNotifier(notif)
	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpUpgrade, Status: "running"}
	if err := svc.Create(op); err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.Status != models.AgentOpPendingApproval {
		t.Fatalf("upgrade op must start pending_approval, got %q", op.Status)
	}
	if len(notif.notified) != 0 {
		t.Fatalf("gated upgrade must not notify at create, got %d", len(notif.notified))
	}
}

// §16.5：exec op 创建即通知（买延迟）；通知失败不影响 202 结果——claim 轮询
// 是正确性轨。
func TestAgentOpCreate_NotifiesExec(t *testing.T) {
	notif := &fakeNotifier{}
	svc := NewAgentOpService(newFakeAgentOpRepo())
	svc.SetNotifier(notif)

	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec}
	if err := svc.Create(op); err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(notif.notified) != 1 {
		t.Fatalf("exec op must notify once, got %d", len(notif.notified))
	}

	// 信号丢失（ErrNoRunner 语义 = 任意 error）：op 仍然落库、不报错。
	svc2 := NewAgentOpService(newFakeAgentOpRepo())
	svc2.SetNotifier(&fakeNotifier{err: context.DeadlineExceeded})
	if err := svc2.Create(&models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec}); err != nil {
		t.Fatalf("notify failure must not fail create: %v", err)
	}
}

// install 经 enroll 对账完成（§9.9），不走 claim 候选，也不发通知。
func TestAgentOpCreate_InstallNotClaimable(t *testing.T) {
	notif := &fakeNotifier{}
	svc := NewAgentOpService(newFakeAgentOpRepo())
	svc.SetNotifier(notif)
	if err := svc.Create(&models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpInstall}); err != nil {
		t.Fatalf("create install: %v", err)
	}
	if len(notif.notified) != 0 {
		t.Fatalf("install must stay silent, notified %d", len(notif.notified))
	}
}

func TestAgentOpApplyStatus_TransitionGuard(t *testing.T) {
	id := uuid.New()
	repo := newFakeAgentOpRepo()
	repo.ops[id] = &models.AgentOp{ID: id, TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpQueued}
	svc := NewAgentOpService(repo)

	// queued→running 合法。
	op, err := svc.ApplyStatus(context.Background(), id, models.AgentOpRunning, "")
	if err != nil || op.Status != models.AgentOpRunning {
		t.Fatalf("queued→running must pass, got %v / %q", err, opStatus(op))
	}
	// running→succeeded 合法，终态落定。
	op, err = svc.ApplyStatus(context.Background(), id, models.AgentOpSucceeded, "done")
	if err != nil || op.Status != models.AgentOpSucceeded {
		t.Fatalf("running→succeeded must pass, got %v / %q", err, opStatus(op))
	}
	// 终态再流转 → 409 冲突。
	_, err = svc.ApplyStatus(context.Background(), id, models.AgentOpFailed, "")
	ae, ok := err.(*common.APIError)
	if !ok || ae.Code != 409 {
		t.Fatalf("terminal op must reject with 409, got %v", err)
	}
	// 未知状态 → 400。
	if _, err := svc.ApplyStatus(context.Background(), id, "zombie", ""); err == nil || !strings.Contains(err.Error(), "unknown agent op status") {
		t.Fatalf("unknown status must 400, got %v", err)
	}
	// 不存在的 op → 404。
	if _, err := svc.ApplyStatus(context.Background(), uuid.New(), models.AgentOpRunning, ""); err == nil {
		t.Fatal("missing op must 404")
	}
}

// §16.5：日志落库 + SSE 扇出；订阅者收到 status/log 事件。
func TestAgentOpAppendLog_PersistsAndPublishes(t *testing.T) {
	id := uuid.New()
	repo := newFakeAgentOpRepo()
	repo.ops[id] = &models.AgentOp{ID: id, TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpRunning}
	stream := NewOpStream()
	svc := NewAgentOpService(repo)
	svc.SetStream(stream)

	events, cancel := stream.Subscribe(id)
	defer cancel()

	if _, err := svc.AppendLog(context.Background(), id, "stdout", "hello"); err != nil {
		t.Fatalf("append log: %v", err)
	}
	ev := <-events
	if ev.Kind != OpEventLog || ev.Log == nil || ev.Log.Chunk != "hello" || ev.Log.Seq != 1 {
		t.Fatalf("subscriber must receive log event seq=1, got %+v", ev)
	}

	// 未知 op → 404（防止恶意 runner 刷孤儿日志行）。
	if _, err := svc.AppendLog(context.Background(), uuid.New(), "stdout", "x"); err == nil {
		t.Fatal("log for missing op must 404")
	}
}

// claim 权威投递轨（coordination-design §2.6）：queued exec/upgrade 均可领取
// 并占坑到 dispatched；install 不在候选；组装失败的 op 留守 queued。
func TestAgentOpClaimForTarget(t *testing.T) {
	repo := newFakeAgentOpRepo()
	asm := &fakeAssembler{errFor: map[uuid.UUID]error{}}
	svc := NewAgentOpService(repo)
	svc.SetPayloadAssembler(asm)

	target := uuid.New()
	exec := &models.AgentOp{ID: uuid.New(), TargetID: target, OpType: models.AgentOpExec, Status: models.AgentOpQueued}
	upg := &models.AgentOp{ID: uuid.New(), TargetID: target, OpType: models.AgentOpUpgrade, Status: models.AgentOpQueued}
	inst := &models.AgentOp{ID: uuid.New(), TargetID: target, OpType: models.AgentOpInstall, Status: models.AgentOpQueued}
	broken := &models.AgentOp{ID: uuid.New(), TargetID: target, OpType: models.AgentOpExec, Status: models.AgentOpQueued}
	asm.errFor[broken.ID] = errors.New("dangling env")
	for _, op := range []*models.AgentOp{exec, upg, inst, broken} {
		repo.ops[op.ID] = op
	}
	repo.queued = []*models.AgentOp{exec, upg, inst, broken}

	claimed, err := svc.ClaimForTarget(context.Background(), target)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	got := map[uuid.UUID]bool{}
	for _, c := range claimed {
		got[c.OpID] = true
	}
	if !got[exec.ID] || !got[upg.ID] {
		t.Fatalf("queued exec+upgrade must be claimable, got %d ops", len(claimed))
	}
	if got[inst.ID] {
		t.Fatal("install must stay queued by design (§9.9)")
	}
	if got[broken.ID] {
		t.Fatal("unassemblable op must stay queued")
	}
	if repo.ops[exec.ID].Status != models.AgentOpDispatched {
		t.Fatalf("claimed op must be dispatched, got %q", repo.ops[exec.ID].Status)
	}
	if repo.ops[broken.ID].Status != models.AgentOpQueued {
		t.Fatalf("unassemblable op must stay queued, got %q", repo.ops[broken.ID].Status)
	}

	// 占坑收敛：已 dispatched 的 op 二次 claim 不再返回（CAS 命中 0）。
	again, err := svc.ClaimForTarget(context.Background(), target)
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	for _, c := range again {
		if c.OpID == exec.ID || c.OpID == upg.ID {
			t.Fatalf("op %s must not be handed out twice", c.OpID)
		}
	}
}

// 组装器未接线（单测 / 降级形态）：claim 返回空、ops 留守 queued。
func TestAgentOpClaimForTarget_WithoutAssemblerIsNoop(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	queued := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpQueued}
	repo.ops[queued.ID] = queued
	repo.queued = []*models.AgentOp{queued}
	claimed, err := svc.ClaimForTarget(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("nil assembler must hand out nothing, got %d", len(claimed))
	}
	if queued.Status != models.AgentOpQueued {
		t.Fatalf("op must stay queued, got %q", queued.Status)
	}
}

// claim 交付丢失兜底：超过 maxAge 的 dispatched op 判 failed 留痕。
func TestSweepDispatchTimeouts_FailsStaleDispatched(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	stale := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpDispatched}
	stale.UpdatedAt = time.Now().Add(-10 * time.Minute)
	fresh := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpDispatched}
	fresh.UpdatedAt = time.Now()
	repo.ops[stale.ID] = stale
	repo.ops[fresh.ID] = fresh

	if err := svc.SweepDispatchTimeouts(context.Background(), 5*time.Minute); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if repo.ops[stale.ID].Status != models.AgentOpFailed {
		t.Fatalf("stale dispatched op must fail, got %q", repo.ops[stale.ID].Status)
	}
	if repo.ops[fresh.ID].Status != models.AgentOpDispatched {
		t.Fatalf("fresh dispatched op must stay, got %q", repo.ops[fresh.ID].Status)
	}
}

func opStatus(op *models.AgentOp) string {
	if op == nil {
		return "<nil>"
	}
	return op.Status
}

// B4：升级审批通过后 pending_approval→queued 并发出 claim 通知（§16.5 死锁
// 修复后的现状语义）。
func TestApproveUpgrade_ReleasesAndNotifies(t *testing.T) {
	repo := newFakeAgentOpRepo()
	notif := &fakeNotifier{}
	svc := NewAgentOpService(repo)
	svc.SetNotifier(notif)
	id := uuid.New()
	target := uuid.New()
	repo.ops[id] = &models.AgentOp{ID: id, TargetID: target, OpType: models.AgentOpUpgrade, Status: models.AgentOpPendingApproval}

	if err := svc.ApproveUpgrade(id, "ops-1"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if repo.ops[id].Status != models.AgentOpQueued {
		t.Fatalf("approved op must be queued, got %q", repo.ops[id].Status)
	}
	if len(notif.notified) != 1 || notif.notified[0] != target {
		t.Fatalf("approved upgrade must notify the target, got %v", notif.notified)
	}
	if !strings.Contains(repo.ops[id].Message, "ops-1") {
		t.Fatalf("approver should be stamped, got %q", repo.ops[id].Message)
	}
}

// B4：非待审批状态的 op 审批须 409，不可重复操作。
func TestApproveUpgrade_OnlyPendingAllowed(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	id := uuid.New()
	repo.ops[id] = &models.AgentOp{ID: id, TargetID: uuid.New(), OpType: models.AgentOpUpgrade, Status: models.AgentOpQueued}
	if err := svc.ApproveUpgrade(id, "ops-1"); err == nil {
		t.Fatal("approving a non-pending op must fail")
	}
	if err := svc.RejectUpgrade(id, "not needed", "ops-1"); err == nil {
		t.Fatal("rejecting a non-pending op must fail")
	}
}

// B4：拒绝关闭 upgrade op，不进 claim 候选，理由留痕。
func TestRejectUpgrade_ClosesWithoutDispatch(t *testing.T) {
	repo := newFakeAgentOpRepo()
	notif := &fakeNotifier{}
	svc := NewAgentOpService(repo)
	svc.SetNotifier(notif)
	id := uuid.New()
	repo.ops[id] = &models.AgentOp{ID: id, TargetID: uuid.New(), OpType: models.AgentOpUpgrade, Status: models.AgentOpPendingApproval}

	if err := svc.RejectUpgrade(id, "version regression risk", "ops-2"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if repo.ops[id].Status != models.AgentOpFailed {
		t.Fatalf("rejected op must be failed, got %q", repo.ops[id].Status)
	}
	if len(notif.notified) != 0 {
		t.Fatalf("rejected upgrade must not notify, got %d", len(notif.notified))
	}
	if !strings.Contains(repo.ops[id].Message, "version regression risk") {
		t.Fatalf("reject reason should be stamped, got %q", repo.ops[id].Message)
	}
}

// B4：审批超时回收（B-11 语义复用）—— 超过 maxAge 的 pending_approval 自动判
// failed；未超时的不受影响。
func TestSweepApprovalTimeouts_AutoRejectsStale(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	stale := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpUpgrade,
		Status: models.AgentOpPendingApproval, CreatedAt: time.Now().Add(-48 * time.Hour)}
	fresh := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpUpgrade,
		Status: models.AgentOpPendingApproval, CreatedAt: time.Now()}
	repo.ops[stale.ID] = stale
	repo.ops[fresh.ID] = fresh

	if err := svc.SweepApprovalTimeouts(context.Background(), 24*time.Hour); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if repo.ops[stale.ID].Status != models.AgentOpFailed {
		t.Fatalf("stale op must be failed, got %q", repo.ops[stale.ID].Status)
	}
	if repo.ops[fresh.ID].Status != models.AgentOpPendingApproval {
		t.Fatalf("fresh op must stay pending, got %q", repo.ops[fresh.ID].Status)
	}
}

// claim 轨 queued 兜底（coordination-design §2.6）：在线 target 上超时未 claim
// 的 exec/upgrade op 显式 failed 并把 runner 版本写进 message；离线 target
// （重连 drain 语义）与 install（enroll 对账）不受影响；无 probe 时不裁决。
func TestSweepQueuedTimeouts_FailsStaleQueuedOnOnlineTarget(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	svc.SetOnlineProbe(func(uuid.UUID) (bool, string) { return true, "26.12.0-rc1" })
	staleExec := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec,
		Status: models.AgentOpQueued, UpdatedAt: time.Now().Add(-15 * time.Minute)}
	repo.ops[staleExec.ID] = staleExec

	if err := svc.SweepQueuedTimeouts(context.Background(), 10*time.Minute); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if repo.ops[staleExec.ID].Status != models.AgentOpFailed {
		t.Fatalf("stale queued op on an online target must be failed, got %q", repo.ops[staleExec.ID].Status)
	}
	if !strings.Contains(repo.ops[staleExec.ID].Message, "26.12.0-rc1") {
		t.Fatalf("message must carry the runner version, got %q", repo.ops[staleExec.ID].Message)
	}
	if !strings.Contains(repo.ops[staleExec.ID].Message, "claim timeout") {
		t.Fatalf("message must state the claim timeout, got %q", repo.ops[staleExec.ID].Message)
	}
}

func TestSweepQueuedTimeouts_FailsStaleQueuedUpgrade(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	svc.SetOnlineProbe(func(uuid.UUID) (bool, string) { return true, "" })
	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpUpgrade,
		Status: models.AgentOpQueued, UpdatedAt: time.Now().Add(-15 * time.Minute)}
	repo.ops[op.ID] = op

	if err := svc.SweepQueuedTimeouts(context.Background(), 10*time.Minute); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if repo.ops[op.ID].Status != models.AgentOpFailed {
		t.Fatalf("stale queued upgrade must be failed, got %q", repo.ops[op.ID].Status)
	}
	if !strings.Contains(repo.ops[op.ID].Message, "version unknown") {
		t.Fatalf("missing version must be stated explicitly, got %q", repo.ops[op.ID].Message)
	}
}

func TestSweepQueuedTimeouts_SkipsOfflineTarget(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	svc.SetOnlineProbe(func(uuid.UUID) (bool, string) { return false, "26.12.0-rc1" })
	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec,
		Status: models.AgentOpQueued, UpdatedAt: time.Now().Add(-48 * time.Hour)}
	repo.ops[op.ID] = op

	if err := svc.SweepQueuedTimeouts(context.Background(), 10*time.Minute); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if repo.ops[op.ID].Status != models.AgentOpQueued {
		t.Fatalf("offline target ops wait for reconnect drain, got %q", repo.ops[op.ID].Status)
	}
}

func TestSweepQueuedTimeouts_SkipsFreshOp(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	svc.SetOnlineProbe(func(uuid.UUID) (bool, string) { return true, "26.12.0-rc1" })
	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec,
		Status: models.AgentOpQueued, UpdatedAt: time.Now()}
	repo.ops[op.ID] = op

	if err := svc.SweepQueuedTimeouts(context.Background(), 10*time.Minute); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if repo.ops[op.ID].Status != models.AgentOpQueued {
		t.Fatalf("fresh op must stay queued, got %q", repo.ops[op.ID].Status)
	}
}

// install 完成 = enroll 对账（§9.9），永不走 claim 投递，不参与 queued sweep。
func TestSweepQueuedTimeouts_SkipsInstallOps(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	svc.SetOnlineProbe(func(uuid.UUID) (bool, string) { return true, "26.12.0-rc1" })
	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpInstall,
		Status: models.AgentOpQueued, UpdatedAt: time.Now().Add(-48 * time.Hour)}
	repo.ops[op.ID] = op

	if err := svc.SweepQueuedTimeouts(context.Background(), 10*time.Minute); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if repo.ops[op.ID].Status != models.AgentOpQueued {
		t.Fatalf("install op must stay queued (enroll 对账 owns it), got %q", repo.ops[op.ID].Status)
	}
}

func TestSweepQueuedTimeouts_NoProbeNoVerdict(t *testing.T) {
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec,
		Status: models.AgentOpQueued, UpdatedAt: time.Now().Add(-48 * time.Hour)}
	repo.ops[op.ID] = op

	if err := svc.SweepQueuedTimeouts(context.Background(), 10*time.Minute); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if repo.ops[op.ID].Status != models.AgentOpQueued {
		t.Fatalf("no probe means no verdict, got %q", repo.ops[op.ID].Status)
	}
}
