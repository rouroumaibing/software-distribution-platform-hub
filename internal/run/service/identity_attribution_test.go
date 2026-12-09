package service

// 身份归属单测（plans/INITIATED-BY-ME-2026-12-09.md §6 / #36 assignee 校验）：
//   1) 公理 1：身份快照只来自认证上下文/触发服务，请求体字段不接受；
//   2) 展示列与身份列分离：preferred_username 优先、客户端值兜底；
//   3) 审批行 requested_by_sub 从所属 run 复制，不在审批侧重新解析；
//   4) ListAll 的 assignee 参数守卫（非法值 / 缺主体 → error，不下发 repo）。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// --- 窄 stub：与 approval_policy_test.go 的 stub 同接口、各自独立，避免耦合 ---

type identityTaskRepo struct{ taskID uuid.UUID }

func (identityTaskRepo) Upsert(*models.TaskRun) error                               { return nil }
func (identityTaskRepo) SaveStatus(uuid.UUID, runnerapi.TaskRunStatusSummary) error { return nil }
func (s identityTaskRepo) GetByRunAndTaskName(uuid.UUID, string) (*models.TaskRun, error) {
	return &models.TaskRun{ID: s.taskID}, nil
}
func (identityTaskRepo) ListByPipelineRunID(uuid.UUID) ([]models.TaskRun, error) { return nil, nil }

type recordingApprovalStore struct{ created []*models.PipelineApproval }

func (s *recordingApprovalStore) Create(a *models.PipelineApproval) error {
	s.created = append(s.created, a)
	return nil
}
func (*recordingApprovalStore) GetByRunAndTask(uuid.UUID, uuid.UUID) (*models.PipelineApproval, error) {
	return nil, context.Canceled // unused in these tests
}
func (*recordingApprovalStore) Update(*models.PipelineApproval) error { return nil }
func (*recordingApprovalStore) ListByRun(uuid.UUID) ([]models.PipelineApproval, error) {
	return nil, nil
}
func (*recordingApprovalStore) ListPending(int) ([]models.PipelineApproval, error) {
	return nil, nil
}
func (*recordingApprovalStore) ListCenter(view, subject string, limit int) ([]models.PipelineApproval, error) {
	return nil, nil
}

// --- 1) 公理 1：身份字段不可由请求体注入 ---

func TestTriggerRequestSubNotClientSettable(t *testing.T) {
	body := []byte(`{"triggeredBy":"alice","triggeredBySub":"forged-sub","triggeredByName":"forged-name"}`)
	var req models.TriggerRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if req.TriggeredBySub != "" || req.TriggeredByName != "" {
		t.Fatalf("身份字段必须不可由请求体注入（json:\"-\"），得到 sub=%q name=%q", req.TriggeredBySub, req.TriggeredByName)
	}
	if req.TriggeredBy != "alice" {
		t.Fatalf("展示列应保留请求体值（兜底语义），得到 %q", req.TriggeredBy)
	}
}

// --- 2) 展示列与身份列分离 ---

func TestTriggerStampsTriggeredBySub(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newFullTestService(&fakeDispatcher{fail: false}, store)
	targetID := uuid.New()
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		TargetID:        &targetID,
		TriggeredBy:     "curl-direct", // 客户端兜底值
		TriggeredBySub:  "u-123",       // handler 注入（token sub）
		TriggeredByName: "Alice",       // handler 注入（preferred_username）
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	run := runs[0]
	if run.TriggeredBySub != "u-123" {
		t.Fatalf("身份列应落认证层注入值，得到 %q", run.TriggeredBySub)
	}
	if run.TriggeredBy != "Alice" {
		t.Fatalf("展示列应优先 preferred_username，得到 %q", run.TriggeredBy)
	}
}

func TestTriggerIdentityAbsentFallsBackDisplay(t *testing.T) {
	// 旧路径（脚本/curl 直传、无认证注入）：展示列保留直传值、身份列留空 ——
	// 「我发起的」查不到属预期（身份未知），不回落展示名匹配（§3 空身份裁定）。
	store := newFakeDispatchStore()
	svc := newFullTestService(&fakeDispatcher{fail: false}, store)
	targetID := uuid.New()
	runs, err := svc.Trigger(uuid.New(), &models.TriggerRequest{
		TargetID:    &targetID,
		TriggeredBy: "tester",
	})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	run := runs[0]
	if run.TriggeredBy != "tester" || run.TriggeredBySub != "" {
		t.Fatalf("兜底语义失真：展示列=%q 身份列=%q", run.TriggeredBy, run.TriggeredBySub)
	}
}

// --- 3) 审批行身份快照从 run 复制 ---

func TestSeedApprovalsInheritsSub(t *testing.T) {
	rec := &recordingApprovalStore{}
	componentID, orgID := uuid.New(), uuid.New()
	svc := &PipelineRunService{
		approvalRepo:  rec,
		taskRepo:      identityTaskRepo{taskID: uuid.New()},
		componentMeta: fakeComponentMeta{componentID: componentID, orgID: orgID},
	}
	run := &models.PipelineRun{
		PipelineID:     uuid.New(),
		TargetID:       uuid.New(),
		CRName:         "pr-identity",
		TriggeredBy:    "cron:nightly",
		TriggeredBySub: "svc:cron:nightly",
	}
	spec := &runnerapi.PipelineRunSpec{
		Tasks: []runnerapi.PipelineTaskSpec{{Name: "deploy-prod", Type: runnerapi.TaskTypeApproval}},
	}
	svc.seedApprovals(run, spec, componentID, orgID, true)
	if len(rec.created) != 1 {
		t.Fatalf("应播种 1 条审批行，得到 %d", len(rec.created))
	}
	pa := rec.created[0]
	if pa.RequestedBySub != "svc:cron:nightly" {
		t.Fatalf("审批行身份列应从 run 复制，得到 %q", pa.RequestedBySub)
	}
	if pa.RequestedBy != "cron:nightly" {
		t.Fatalf("审批行展示列应从 run 复制，得到 %q", pa.RequestedBy)
	}
}

// --- 4) ListAll 的 assignee 守卫（N-2 §4.1）---

func TestListAllAssigneeValidation(t *testing.T) {
	svc := &PipelineRunService{repo: newFakePipelineRunStore()}
	if _, _, err := svc.ListAll(common.Pagination{}, "", uuid.Nil, nil, "", "everyone", "u"); err == nil {
		t.Fatal("assignee 非 me 应报错（handler 层 400，service 层兜底）")
	}
	if _, _, err := svc.ListAll(common.Pagination{}, "", uuid.Nil, nil, "", "me", ""); err == nil {
		t.Fatal("assignee=me 缺登录主体应报错，不得静默返回全量")
	}
	if _, _, err := svc.ListAll(common.Pagination{}, "", uuid.Nil, nil, "", "me", "u-123"); err != nil {
		t.Fatalf("合法组合不应报错: %v", err)
	}
	if _, _, err := svc.ListAll(common.Pagination{}, "", uuid.Nil, nil, "", "", ""); err != nil {
		t.Fatalf("不传 assignee 应保持既有行为: %v", err)
	}
}
