package service

// AgentOpService 单测：枚举守卫、target 必填、创建即 queued；§16.5 扩展 ——
// 状态流转守卫（409 / 终态不可变）、创建即派发、离线留守、connect 排水。

import (
	"context"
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
	out := make([]models.AgentOp, 0, len(f.queued))
	for _, op := range f.queued {
		out = append(out, *op)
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

type fakeDispatcher struct {
	dispatched []*models.AgentOp
	err        error
	hasConn    bool
}

func (f *fakeDispatcher) HasLocalConn(targetID uuid.UUID) bool { return f.hasConn }

func (f *fakeDispatcher) Dispatch(op *models.AgentOp) error {
	if f.err != nil {
		return f.err
	}
	f.dispatched = append(f.dispatched, op)
	return nil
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

// B4：upgrade op 创建即入审批闸（pending_approval），不在创建时派发——
// 高危自升级必须人工批准后才进 queued。
func TestAgentOpCreate_UpgradeGatedPendingApproval(t *testing.T) {
	disp := &fakeDispatcher{}
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	svc.SetDispatcher(disp)
	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpUpgrade, Status: "running"}
	if err := svc.Create(op); err != nil {
		t.Fatalf("create: %v", err)
	}
	if op.Status != models.AgentOpPendingApproval {
		t.Fatalf("upgrade op must start pending_approval, got %q", op.Status)
	}
	if len(disp.dispatched) != 0 {
		t.Fatalf("gated upgrade must not dispatch at create, got %d", len(disp.dispatched))
	}
}

// §16.5：exec op 创建即派发；派发失败（离线）不影响 202 结果。
func TestAgentOpCreate_DispatchesExec(t *testing.T) {
	repo := newFakeAgentOpRepo()
	disp := &fakeDispatcher{}
	svc := NewAgentOpService(repo)
	svc.SetDispatcher(disp)

	op := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec}
	if err := svc.Create(op); err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(disp.dispatched) != 1 {
		t.Fatalf("exec op must be dispatched once, got %d", len(disp.dispatched))
	}

	// 离线（ErrNoRunner 语义 = 任意 error）：op 仍然落库、不报错。
	dispErr := &fakeDispatcher{err: context.DeadlineExceeded}
	svc2 := NewAgentOpService(newFakeAgentOpRepo())
	svc2.SetDispatcher(dispErr)
	if err := svc2.Create(&models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec}); err != nil {
		t.Fatalf("dispatch failure must not fail create: %v", err)
	}
}

// §16.5 裁定：install/upgrade 不派发（bootstrap 流程独立特性）。
func TestAgentOpCreate_InstallUpgradeNotDispatched(t *testing.T) {
	disp := &fakeDispatcher{}
	svc := NewAgentOpService(newFakeAgentOpRepo())
	svc.SetDispatcher(disp)
	for _, typ := range []string{models.AgentOpInstall, models.AgentOpUpgrade} {
		if err := svc.Create(&models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: typ}); err != nil {
			t.Fatalf("create %s: %v", typ, err)
		}
	}
	if len(disp.dispatched) != 0 {
		t.Fatalf("install/upgrade must stay queued, dispatched %d", len(disp.dispatched))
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

// §16.5：runner 重连时排水 —— queued exec op 全部补派发。
func TestAgentOpDrainTarget_RedispatchesQueued(t *testing.T) {
	repo := newFakeAgentOpRepo()
	disp := &fakeDispatcher{}
	svc := NewAgentOpService(repo)
	svc.SetDispatcher(disp)

	a, b := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpQueued},
		&models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpQueued}
	repo.queued = []*models.AgentOp{a, b}
	if err := svc.DrainTarget(context.Background(), uuid.New()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if len(disp.dispatched) != 2 {
		t.Fatalf("drain must redispatch all queued exec ops, got %d", len(disp.dispatched))
	}
}

func opStatus(op *models.AgentOp) string {
	if op == nil {
		return "<nil>"
	}
	return op.Status
}

// B4：升级审批通过后 pending_approval→queued 并派发到在线 runner（修 §16.5
// 死锁：此前 upgrade 在 tryDispatch 被排除，永远 queued 无法升级）。
func TestApproveUpgrade_ReleasesAndDispatches(t *testing.T) {
	repo := newFakeAgentOpRepo()
	disp := &fakeDispatcher{}
	svc := NewAgentOpService(repo)
	svc.SetDispatcher(disp)
	id := uuid.New()
	repo.ops[id] = &models.AgentOp{ID: id, TargetID: uuid.New(), OpType: models.AgentOpUpgrade, Status: models.AgentOpPendingApproval}

	if err := svc.ApproveUpgrade(id, "ops-1"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if repo.ops[id].Status != models.AgentOpQueued {
		t.Fatalf("approved op must be queued, got %q", repo.ops[id].Status)
	}
	if len(disp.dispatched) != 1 {
		t.Fatalf("approved upgrade must dispatch, got %d", len(disp.dispatched))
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

// B4：拒绝关闭 upgrade op，不派发，理由留痕。
func TestRejectUpgrade_ClosesWithoutDispatch(t *testing.T) {
	repo := newFakeAgentOpRepo()
	disp := &fakeDispatcher{}
	svc := NewAgentOpService(repo)
	svc.SetDispatcher(disp)
	id := uuid.New()
	repo.ops[id] = &models.AgentOp{ID: id, TargetID: uuid.New(), OpType: models.AgentOpUpgrade, Status: models.AgentOpPendingApproval}

	if err := svc.RejectUpgrade(id, "version regression risk", "ops-2"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if repo.ops[id].Status != models.AgentOpFailed {
		t.Fatalf("rejected op must be failed, got %q", repo.ops[id].Status)
	}
	if len(disp.dispatched) != 0 {
		t.Fatalf("rejected upgrade must not dispatch, got %d", len(disp.dispatched))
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

// pending 泵（M-4 同族）：审批落在非连接持有副本时直推必失败且无重连兜底。
// 三行为：持连接 → 派发；install 刻意留守；standby（无本地连接）零动作。
func TestRunPendingDeliveryPump(t *testing.T) {
	disp := &fakeDispatcher{hasConn: true}
	repo := newFakeAgentOpRepo()
	svc := NewAgentOpService(repo)
	svc.SetDispatcher(disp)

	exec := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpQueued}
	upg := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpUpgrade, Status: models.AgentOpQueued}
	inst := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpInstall, Status: models.AgentOpQueued}
	for _, op := range []*models.AgentOp{exec, upg, inst} {
		repo.ops[op.ID] = op
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.RunPendingDelivery(ctx, 20*time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(disp.dispatched) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := map[uuid.UUID]bool{}
	for _, op := range disp.dispatched {
		got[op.ID] = true
	}
	if !got[exec.ID] || !got[upg.ID] {
		t.Fatalf("queued exec+upgrade must be pumped, got %d ops", len(disp.dispatched))
	}
	if got[inst.ID] {
		t.Fatal("install must stay queued by design (§9.9)")
	}

	// standby 剪枝：HasLocalConn=false 时泵不派发
	disp2 := &fakeDispatcher{}
	repo2 := newFakeAgentOpRepo()
	svc2 := NewAgentOpService(repo2)
	svc2.SetDispatcher(disp2)
	standby := &models.AgentOp{ID: uuid.New(), TargetID: uuid.New(), OpType: models.AgentOpExec, Status: models.AgentOpQueued}
	repo2.ops[standby.ID] = standby
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go svc2.RunPendingDelivery(ctx2, 20*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	if len(disp2.dispatched) != 0 {
		t.Fatal("standby replica must not push ops whose conn lives elsewhere")
	}
}
