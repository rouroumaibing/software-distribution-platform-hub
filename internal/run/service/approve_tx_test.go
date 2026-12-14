package service

// Approve 双写事务化单测（#4 收口）：job 入队 + 审批记录置终态经
// ApproveTxCoordinator 同事务提交；任一写失败 → 整体失败（决策未接受，
// 客户端可重试），消灭 Approved-but-ungranted 窗口。
// fake coordinator 同步执行 fn——真实 *gorm.DB.Transaction 的提交/回滚语义
// 由 pytest 部署链路覆盖，这里验证的是顺序与失败传播语义。

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// approvalTaskStore resolves any task name to an Approval-type task
// (Approve's precondition).
type approvalTaskStore struct{}

func (approvalTaskStore) Upsert(*models.TaskRun) error { return nil }
func (approvalTaskStore) SaveStatus(uuid.UUID, runnerapi.TaskRunStatusSummary) error {
	return nil
}
func (approvalTaskStore) GetByRunAndTaskName(_ uuid.UUID, name string) (*models.TaskRun, error) {
	return &models.TaskRun{TaskName: name, Type: runnerapi.TaskTypeApproval}, nil
}
func (approvalTaskStore) ListByPipelineRunID(uuid.UUID) ([]models.TaskRun, error) {
	return nil, nil
}

// pendingApprovalStore serves one Pending approval row and records updates.
type pendingApprovalStore struct {
	row        *models.PipelineApproval
	updateErr  error
	updatedCnt int
}

func (s *pendingApprovalStore) Create(*models.PipelineApproval) error { return nil }
func (s *pendingApprovalStore) GetByRunAndTask(uuid.UUID, uuid.UUID) (*models.PipelineApproval, error) {
	return s.row, nil
}
func (s *pendingApprovalStore) Update(a *models.PipelineApproval) error {
	if s.updateErr != nil {
		return s.updateErr
	}
	cp := *a
	s.row = &cp
	s.updatedCnt++
	return nil
}
func (s *pendingApprovalStore) ListByRun(uuid.UUID) ([]models.PipelineApproval, error) {
	return nil, nil
}
func (s *pendingApprovalStore) ListPending(int) ([]models.PipelineApproval, error) { return nil, nil }
func (s *pendingApprovalStore) ListCenter(string, string, int) ([]models.PipelineApproval, error) {
	return nil, nil
}

// syncApproveTxCoordinator：fn 同步执行；commitErr != nil 时 fn 成功后仍返回
// 错误（模拟事务提交失败——两写已"执行"但对外未生效）。jobs/approvals 直接
// 用既有 fake（fakeDispatchStore 已实现全接口），等价于"同一事务快照"。
type syncApproveTxCoordinator struct {
	jobs      *fakeDispatchStore
	approvals *pendingApprovalStore
	commitErr error
}

func (c *syncApproveTxCoordinator) WithinApprovalTx(fn func(DispatchJobStore, PipelineApprovalStore) error) error {
	if err := fn(c.jobs, c.approvals); err != nil {
		return err // 模拟回滚：错误直接冒泡，调用方视决策为未接受
	}
	return c.commitErr
}

func approveFixture(coordinator ApproveTxCoordinator) (*PipelineRunService, *models.PipelineRun, *pendingApprovalStore) {
	run := &models.PipelineRun{
		ID:         uuid.New(),
		PipelineID: uuid.New(),
		TargetID:   uuid.New(),
		CRName:     "pr-tx",
		Phase:      runnerapi.PipelineRunWaitingApproval,
	}
	rs := newFakePipelineRunStore()
	_ = rs.Create(run)
	approvals := &pendingApprovalStore{
		row: &models.PipelineApproval{
			ID:     uuid.New(),
			RunID:  run.ID,
			Status: "Pending",
		},
	}
	svc := &PipelineRunService{
		repo:         rs,
		taskRepo:     approvalTaskStore{},
		dispatcher:   &controlDispatcher{},
		dispatchRepo: newFakeDispatchStore(),
		approvalRepo: approvals,
		approveTx:    coordinator,
	}
	return svc, run, approvals
}

func TestApproveTxCommitWritesBothRows(t *testing.T) {
	jobs := newFakeDispatchStore()
	approvals := &pendingApprovalStore{row: &models.PipelineApproval{ID: uuid.New(), Status: "Pending"}}
	coord := &syncApproveTxCoordinator{jobs: jobs, approvals: approvals}
	svc, run, _ := approveFixture(coord)

	if err := svc.Approve(context.Background(), run.PipelineID, run.ID, "deploy", true, "alice"); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	for _, j := range jobs.all() {
		if j.Kind != models.DispatchKindApprove {
			t.Errorf("job kind = %q, want approve", j.Kind)
		}
	}
	if approvals.row.Status != "Approved" || approvals.row.Approver != "alice" || approvals.row.DecidedAt == nil {
		t.Fatalf("approval row not stamped: %+v", approvals.row)
	}
}

func TestApproveTxUpdateFailureRejectsDecision(t *testing.T) {
	jobs := newFakeDispatchStore()
	approvals := &pendingApprovalStore{
		row:       &models.PipelineApproval{ID: uuid.New(), Status: "Pending"},
		updateErr: errors.New("db write failed"),
	}
	coord := &syncApproveTxCoordinator{jobs: jobs, approvals: approvals}
	svc, run, _ := approveFixture(coord)

	// 审批记录写失败 → 整体失败返回（真实实现里事务回滚 job 也一并撤销）：
	// 决策未被接受，客户端重试即从头走，消灭 Approved-but-ungranted。
	if err := svc.Approve(context.Background(), run.PipelineID, run.ID, "deploy", true, "alice"); err == nil {
		t.Fatal("审批记录写失败必须让整个决策失败返回，不得只 Warn")
	}
}
