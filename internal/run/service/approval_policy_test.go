package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// 覆盖 backlog B-11 的两个子项（全部内存 fake，无需 Postgres / 集群）：
//   - 审批超时：超时未决策的审批自动拒绝，而不是无限期挂起（Epic 8）；
//   - 生产强审批：向生产环境触发的运行必须带人工审核阶段（平台级策略）。

// ---- 审批超时：纯谓词 ------------------------------------------------------

func TestApprovalExpired(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	cases := []struct {
		name    string
		timeout int
		now     time.Time
		want    bool
	}{
		{"未配置超时 = 无限期等待，永不超时", 0, created.Add(1000 * time.Hour), false},
		{"负数同样视为未配置", -5, created.Add(1000 * time.Hour), false},
		{"恰好到时限不算超时（严格大于，免临界抖动）", 60, created.Add(60 * time.Second), false},
		{"超过时限 1 秒即超时", 60, created.Add(61 * time.Second), true},
		{"还差 1 秒不超时", 60, created.Add(59 * time.Second), false},
		{"创建时间在未来（时钟回拨）不超时", 60, created.Add(-time.Hour), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ApprovalExpired(created, tc.timeout, tc.now); got != tc.want {
				t.Fatalf("want %v, got %v", tc.want, got)
			}
		})
	}
}

func TestHasApprovalGate(t *testing.T) {
	if HasApprovalGate(nil) {
		t.Fatalf("no tasks = no gate")
	}
	if HasApprovalGate([]runnerapi.PipelineTaskSpec{{Type: runnerapi.TaskTypeBuild}}) {
		t.Fatalf("build tasks are not an approval gate")
	}
	if !HasApprovalGate([]runnerapi.PipelineTaskSpec{
		{Type: runnerapi.TaskTypeBuild},
		{Type: runnerapi.TaskTypeApproval},
	}) {
		t.Fatalf("one approval task is a gate")
	}
}

// ---- 审批超时：编排 --------------------------------------------------------

type stubApprovalStore struct {
	pending []models.PipelineApproval
	updated []models.PipelineApproval
}

func (s *stubApprovalStore) Create(*models.PipelineApproval) error { return nil }
func (s *stubApprovalStore) GetByRunAndTask(uuid.UUID, uuid.UUID) (*models.PipelineApproval, error) {
	return nil, errors.New("not used")
}
func (s *stubApprovalStore) Update(a *models.PipelineApproval) error {
	cp := *a
	s.updated = append(s.updated, cp)
	// Mirror the real store: a decided row is what ListByRun returns afterwards,
	// so the orchestrator (taskStates) reads ApprovalDecided on its next pass.
	for i := range s.pending {
		if s.pending[i].ID == a.ID || (s.pending[i].RunID == a.RunID && s.pending[i].TaskRunID != nil && a.TaskRunID != nil && *s.pending[i].TaskRunID == *a.TaskRunID) {
			s.pending[i] = cp
		}
	}
	if len(s.pending) == 0 {
		s.pending = append(s.pending, cp)
	}
	return nil
}
func (s *stubApprovalStore) ListByRun(uuid.UUID) ([]models.PipelineApproval, error) {
	return append([]models.PipelineApproval(nil), s.pending...), nil
}
func (s *stubApprovalStore) ListPending(int) ([]models.PipelineApproval, error) {
	return s.pending, nil
}
func (s *stubApprovalStore) ListCenter(view, subject string, limit int) ([]models.PipelineApproval, error) {
	return nil, nil
}

// ClaimDecision mirrors the real store's CAS: only a still-Pending row can be
// claimed, so the sweep takes the same path it takes in production.
func (s *stubApprovalStore) ClaimDecision(id uuid.UUID, status, approver, comment string, decidedAt time.Time) (int64, error) {
	for i := range s.pending {
		if s.pending[i].ID != id {
			continue
		}
		if s.pending[i].Status != "Pending" {
			return 0, nil
		}
		s.pending[i].Status = status
		s.pending[i].Approver = approver
		s.pending[i].DecisionComment = comment
		d := decidedAt
		s.pending[i].DecidedAt = &d
		s.updated = append(s.updated, s.pending[i])
		return 1, nil
	}
	return 0, nil
}

func (s *stubApprovalStore) ReleaseAutoClaim(id uuid.UUID, autoApprover string) error {
	for i := range s.pending {
		if s.pending[i].ID == id && s.pending[i].Approver == autoApprover {
			s.pending[i].Status = "Pending"
			s.pending[i].Approver = ""
			s.pending[i].DecidedAt = nil
		}
	}
	return nil
}

type stubTaskRunStore struct {
	taskName string
	taskID   uuid.UUID
}

func (s stubTaskRunStore) ListAttempts(uuid.UUID) ([]models.TaskRunAttempt, error) { return nil, nil }
func (s stubTaskRunStore) ArchiveAttempt(*models.TaskRun, string, string) error    { return nil }

func (stubTaskRunStore) Upsert(*models.TaskRun) error                               { return nil }
func (stubTaskRunStore) SaveStatus(uuid.UUID, runnerapi.TaskRunStatusSummary) error { return nil }
func (stubTaskRunStore) GetByRunAndTaskName(uuid.UUID, string) (*models.TaskRun, error) {
	return nil, errors.New("not used")
}
func (s stubTaskRunStore) ListByPipelineRunID(uuid.UUID) ([]models.TaskRun, error) {
	return []models.TaskRun{{ID: s.taskID, TaskName: s.taskName, Type: runnerapi.TaskTypeApproval, Phase: runnerapi.TaskRunPending}}, nil
}

type stubStageStore struct{ id uuid.UUID }

func (s stubStageStore) ListByPipelineID(uuid.UUID) ([]pipelinemodels.PipelineStage, error) {
	return []pipelinemodels.PipelineStage{{ID: s.id, Name: "审批", Sequence: 1}}, nil
}

type stubTemplateStore struct {
	timeout int
	stageID uuid.UUID
}

func (s stubTemplateStore) ListAll() ([]pipelinemodels.PipelineTaskTemplate, error) {
	return nil, nil
}

func (s stubTemplateStore) ListByStageID(uuid.UUID) ([]pipelinemodels.PipelineTaskTemplate, error) {
	cfg, _ := jsonMarshalApprovalConfig(int64(s.timeout))
	return []pipelinemodels.PipelineTaskTemplate{{
		Name:           "deploy-prod",
		Type:           runnerapi.TaskTypeApproval,
		ApprovalConfig: cfg,
	}}, nil
}

func (s stubTemplateStore) ListByPipelineID(uuid.UUID) (map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate, error) {
	rows, _ := s.ListByStageID(uuid.Nil)
	return map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate{s.stageID: rows}, nil
}

func jsonMarshalApprovalConfig(timeout int64) (datatypes.JSON, error) {
	return datatypes.JSON([]byte(`{"requiredApprovals":1,"timeoutSeconds":` + itoa64(timeout) + `}`)), nil
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// timeoutFixture 构造一个"某 run 有一条挂起审批、其任务声明了 timeout"的场景。
func timeoutFixture(t *testing.T, timeout int, age time.Duration) (*PipelineRunService, *stubApprovalStore) {
	t.Helper()
	runID := uuid.New()
	taskRunID := uuid.New()
	stageID := uuid.New()

	runs := newFakePipelineRunStore()
	run := &models.PipelineRun{
		PipelineID:    uuid.New(),
		EnvironmentID: uuid.New(),
		CRName:        "pr-abc",
		Phase:         runnerapi.PipelineRunWaitingApproval,
	}
	run.ID = runID
	if err := runs.Create(run); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	approvals := &stubApprovalStore{pending: []models.PipelineApproval{{
		RunID:       runID,
		TaskRunID:   &taskRunID,
		Status:      "Pending",
		RequestedBy: "alice",
		CreatedAt:   time.Now().Add(-age),
	}}}
	// The orchestrator reads the trigger-time spec from the latest apply row
	// (latestApply); seed a completed one so advance() can decide the gate.
	dispatch := newFakeDispatchStore()
	apply := &runnerapi.ApplyPipelineRunPayload{
		Name: "pr-abc", Namespace: "sdp-runs",
		Spec: runnerapi.PipelineRunSpec{PipelineRef: "p", Tasks: []runnerapi.PipelineTaskSpec{
			{Name: "deploy-prod", Type: runnerapi.TaskTypeApproval},
		}},
	}
	raw, err := json.Marshal(apply)
	if err != nil {
		t.Fatalf("seed apply: %v", err)
	}
	if err := dispatch.Create(&models.DispatchJob{
		PipelineRunID: runID, EnvironmentID: run.EnvironmentID, Kind: models.DispatchKindApply,
		ExecKind: models.ExecKindKubernetes, State: models.DispatchJobCompleted,
		Payload: datatypes.JSON(raw),
	}); err != nil {
		t.Fatalf("seed apply row: %v", err)
	}
	return &PipelineRunService{
		repo:             runs,
		taskRepo:         stubTaskRunStore{taskName: "deploy-prod", taskID: taskRunID},
		pipelineRepo:     fakePipelineDefStore{version: 1},
		stageRepo:        stubStageStore{id: stageID},
		taskTemplateRepo: stubTemplateStore{timeout: timeout, stageID: stageID},
		dispatchRepo:     dispatch,
		approvalRepo:     approvals,
	}, approvals
}

func TestSweepApprovalTimeouts_AutoRejectsExpiredApproval(t *testing.T) {
	svc, approvals := timeoutFixture(t, 60, 10*time.Minute)

	closed, err := svc.SweepApprovalTimeouts(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if closed != 1 {
		t.Fatalf("want 1 auto-closed approval, got %d", closed)
	}
	// The decision is hub-local: the approval row is stamped Cancelled with the
	// system actor, and the orchestrator fails the whole run (ruling A).
	if len(approvals.updated) != 1 || approvals.updated[0].Status != "Cancelled" {
		t.Fatalf("approval must be closed hub-side, got %+v", approvals.updated)
	}
	if approvals.updated[0].Approver != AutoTimeoutApprover {
		t.Fatalf("the actor must be identifiable as the system, got %q", approvals.updated[0].Approver)
	}
	if n := len(svc.dispatchRepo.(*fakeDispatchStore).all()); n != 1 {
		t.Fatalf("an approval timeout must not enqueue any dispatch job (only the seeded apply row), got %d", n)
	}
	run, err := svc.repo.GetByID(approvals.updated[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Phase != runnerapi.PipelineRunFailed {
		t.Fatalf("run must fail on timeout rejection (ruling A), got %s", run.Phase)
	}
	if approvals.updated[0].DecidedAt == nil {
		t.Fatalf("a closed approval must carry decidedAt (audit)")
	}
}

func TestSweepApprovalTimeouts_LeavesUnexpiredAlone(t *testing.T) {
	svc, approvals := timeoutFixture(t, 3600, time.Minute)

	closed, err := svc.SweepApprovalTimeouts(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if closed != 0 || len(approvals.updated) != 0 {
		t.Fatalf("an unexpired approval must be untouched, closed=%d", closed)
	}
}

// timeoutSeconds=0 = 无限期等待（契约原文），绝不能被当成"立刻超时"整批关掉。
func TestSweepApprovalTimeouts_ZeroTimeoutWaitsForever(t *testing.T) {
	svc, _ := timeoutFixture(t, 0, 1000*time.Hour)

	closed, err := svc.SweepApprovalTimeouts(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if closed != 0 {
		t.Fatalf("a task without a timeout must never be auto-closed, closed=%d", closed)
	}
}

// An offline target does not defer the timeout: the decision is hub-local,
// so the approval closes and the run fails with or without a reachable target.
func TestSweepApprovalTimeouts_OfflineTargetStillAutoRejects(t *testing.T) {
	svc, approvals := timeoutFixture(t, 60, 10*time.Minute)

	closed, err := svc.SweepApprovalTimeouts(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if closed != 1 {
		t.Fatalf("offline no longer defers the timeout: want 1 closed, got %d", closed)
	}
	if len(approvals.updated) != 1 || approvals.updated[0].Status != "Cancelled" {
		t.Fatalf("approval must be closed (decision durable in PG), got %+v", approvals.updated)
	}
	if n := len(svc.dispatchRepo.(*fakeDispatchStore).all()); n != 1 {
		t.Fatalf("an offline timeout must not enqueue any dispatch job (only the seeded apply row), got %d", n)
	}
}

// 未装配审批记录（broker-only 路径）时是一次安全空转，不 panic。
func TestSweepApprovalTimeouts_WithoutStoreIsNoop(t *testing.T) {
	svc := &PipelineRunService{}
	closed, err := svc.SweepApprovalTimeouts(context.Background(), time.Now())
	if err != nil || closed != 0 {
		t.Fatalf("want a no-op, got closed=%d err=%v", closed, err)
	}
}

func TestRunApprovalTimeouts_DisabledByZeroInterval(t *testing.T) {
	svc, approvals := timeoutFixture(t, 60, time.Hour)
	// 立即返回 = 不启动 ticker，也不扫第一轮。
	done := make(chan struct{})
	go func() { svc.RunApprovalTimeouts(context.Background(), 0); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("a zero interval must return immediately")
	}
	if len(approvals.updated) != 0 {
		t.Fatalf("disabled loop must not sweep")
	}
}

// ---- 生产强审批 ------------------------------------------------------------

type stubProductionPolicy struct {
	prod []uuid.UUID
	err  error
	got  [][]uuid.UUID
}

func (s *stubProductionPolicy) ProductionEnvironments(ids []uuid.UUID) ([]uuid.UUID, error) {
	s.got = append(s.got, ids)
	if s.err != nil {
		return nil, s.err
	}
	return s.prod, nil
}

// approvalGateService 与 newFullTestService 同构，但定义里**带**一个人工审核阶段。
func approvalGateService(store DispatchJobStore) *PipelineRunService {
	svc := newFullTestService(store)
	svc.taskTemplateRepo = gateTemplateStore{}
	return svc
}

type gateTemplateStore struct{}

func (gateTemplateStore) ListAll() ([]pipelinemodels.PipelineTaskTemplate, error) {
	return nil, nil
}

func (gateTemplateStore) ListByStageID(uuid.UUID) ([]pipelinemodels.PipelineTaskTemplate, error) {
	return []pipelinemodels.PipelineTaskTemplate{
		{Name: "build", Type: runnerapi.TaskTypeBuild, ScriptArgs: datatypes.JSON("[]"),
			Produces: datatypes.JSON("[]"), Consumes: datatypes.JSON("[]"), RetryPolicy: datatypes.JSON(`{"maxRetries":0}`)},
		{Name: "approve", Type: runnerapi.TaskTypeApproval, ScriptArgs: datatypes.JSON("[]"),
			Produces: datatypes.JSON("[]"), Consumes: datatypes.JSON("[]"), RetryPolicy: datatypes.JSON(`{"maxRetries":0}`)},
	}, nil
}

func (gateTemplateStore) ListByPipelineID(uuid.UUID) (map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate, error) {
	rows, _ := gateTemplateStore{}.ListByStageID(uuid.Nil)
	return map[uuid.UUID][]pipelinemodels.PipelineTaskTemplate{uuid.Nil: rows}, nil
}

// prodGuardFixture wires a full service whose environment meta knows one
// environment bound to the pipeline's component, and returns both.
func prodGuardFixture(store *fakeDispatchStore) (*PipelineRunService, *EnvironmentBinding) {
	svc := newFullTestService(store)
	componentID := uuid.New()
	env := &EnvironmentBinding{ID: uuid.New(), ComponentID: componentID, Namespace: "ns", Access: "kubeconfig"}
	svc.componentMeta = fakeComponentMeta{componentID: componentID, orgID: uuid.New()}
	svc.environmentMeta = multiEnvMeta{envs: map[uuid.UUID]EnvironmentBinding{env.ID: *env}}
	return svc, env
}

func TestProductionGuard_RefusesProductionTriggerWithoutApprovalGate(t *testing.T) {
	store := newFakeDispatchStore()
	svc, env := prodGuardFixture(store)
	svc.productionPolicy = &stubProductionPolicy{prod: []uuid.UUID{env.ID}}

	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID})

	if err == nil {
		t.Fatalf("a production trigger without an approval gate must be refused")
	}
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("want *common.APIError, got %T (%v)", err, err)
	}
	if ae.Code != http.StatusConflict || ae.ErrorCode != "ERR.08409005" {
		t.Fatalf("want 409 / ERR.08409005, got %d / %s", ae.Code, ae.ErrorCode)
	}
	if len(ae.Reasons) != 1 {
		t.Fatalf("the refusal must carry a structured reason, got %v", ae.Reasons)
	}
	// 拒绝必须发生在**建 run 之前**：半途拒绝会留下一个不该存在的运行。
	if len(runs) != 0 {
		t.Fatalf("no run may be created when the policy refuses the trigger, got %d", len(runs))
	}
	if len(store.all()) != 0 {
		t.Fatalf("no dispatch job may be enqueued when the trigger is refused")
	}
}

func TestProductionGuard_RefusesFanoutBeforeCreatingAnyRun(t *testing.T) {
	store := newFakeDispatchStore()
	svc, env := prodGuardFixture(store)
	other := EnvironmentBinding{ID: uuid.New(), ComponentID: env.ComponentID, Namespace: "ns-b", Access: "kubeconfig"}
	svc.environmentMeta = multiEnvMeta{envs: map[uuid.UUID]EnvironmentBinding{env.ID: *env, other.ID: other}}
	svc.productionPolicy = &stubProductionPolicy{prod: []uuid.UUID{env.ID}}

	if _, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentIDs: []uuid.UUID{other.ID, env.ID}}); err == nil {
		t.Fatalf("one production environment in a fan-out must refuse the whole trigger")
	}
	if len(store.all()) != 0 {
		t.Fatalf("a refused fan-out must not leave partial runs/jobs behind")
	}
}

func TestProductionGuard_AllowsProductionWithApprovalGate(t *testing.T) {
	store := newFakeDispatchStore()
	svc, env := prodGuardFixture(store)
	svc.taskTemplateRepo = gateTemplateStore{}
	svc.productionPolicy = &stubProductionPolicy{prod: []uuid.UUID{env.ID}}

	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID})
	if err != nil {
		t.Fatalf("a production pipeline WITH an approval gate must be allowed: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("want 1 run, got %d", len(runs))
	}
}

func TestProductionGuard_AllowsNonProductionWithoutGate(t *testing.T) {
	svc, env := prodGuardFixture(newFakeDispatchStore())
	policy := &stubProductionPolicy{prod: nil} // 该环境不是生产环境
	svc.productionPolicy = policy

	if _, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID}); err != nil {
		t.Fatalf("non-production triggers are unaffected: %v", err)
	}
	if len(policy.got) != 1 || len(policy.got[0]) != 1 || policy.got[0][0] != env.ID {
		t.Fatalf("the policy must be asked about the named environment, got %v", policy.got)
	}
}

// 策略查询失败 ⇒ 拒绝（fail-closed）。放行一个本该被审批卡住的生产发布，代价远大于
// 一次"稍后重试触发"。
func TestProductionGuard_FailsClosedWhenPolicyLookupFails(t *testing.T) {
	svc, env := prodGuardFixture(newFakeDispatchStore())
	svc.productionPolicy = &stubProductionPolicy{err: errors.New("db down")}

	_, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID})
	if err == nil {
		t.Fatalf("a policy lookup failure must refuse the trigger, not allow it")
	}
}

// 未装配策略 = 没有平台级生产规则，触发照旧（与鉴权关闭时管理面裸挂同一口径）。
func TestProductionGuard_NoPolicyWiredAllows(t *testing.T) {
	svc, env := prodGuardFixture(newFakeDispatchStore())
	if _, err := svc.Trigger(uuid.New(), &models.TriggerRequest{EnvironmentID: &env.ID}); err != nil {
		t.Fatalf("without a policy, triggers are unaffected: %v", err)
	}
}

func TestProductionGuardEnvironments(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	if got := productionGuardEnvironments(a, nil); len(got) != 1 || got[0] != a {
		t.Fatalf("single-environment trigger must yield exactly that environment, got %v", got)
	}
	if got := productionGuardEnvironments(a, []uuid.UUID{b}); len(got) != 1 || got[0] != b {
		t.Fatalf("fan-out wins over the single field, got %v", got)
	}
	if got := productionGuardEnvironments(uuid.Nil, nil); got != nil {
		t.Fatalf("no environment named = nothing to guard, got %v", got)
	}
}
