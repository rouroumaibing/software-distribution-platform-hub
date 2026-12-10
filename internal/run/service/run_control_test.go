package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// controlDispatcher records the rerun / cancel payloads the service pushes and
// can be toggled offline to exercise the ErrNoRunner branch.
type controlDispatcher struct {
	rerun  *runnerapi.RerunTaskPayload
	cancel *runnerapi.CancelPipelineRunPayload
	fail   error
}

func (d *controlDispatcher) Dispatch(context.Context, uuid.UUID, *runnerapi.ApplyPipelineRunPayload) error {
	return nil
}

func (d *controlDispatcher) HasLocalConn(uuid.UUID) bool { return false }
func (d *controlDispatcher) Approve(context.Context, uuid.UUID, *runnerapi.ApproveTaskPayload) error {
	return nil
}
func (d *controlDispatcher) RolloutControl(context.Context, uuid.UUID, *runnerapi.RolloutControlPayload) error {
	return nil
}
func (d *controlDispatcher) RerunTask(_ context.Context, _ uuid.UUID, p *runnerapi.RerunTaskPayload) error {
	if d.fail != nil {
		return d.fail
	}
	d.rerun = p
	return nil
}
func (d *controlDispatcher) CancelPipelineRun(_ context.Context, _ uuid.UUID, p *runnerapi.CancelPipelineRunPayload) error {
	if d.fail != nil {
		return d.fail
	}
	d.cancel = p
	return nil
}

// taskRunStoreWithTask returns a TaskRun for any name so the rerun precondition
// (task belongs to the run) is satisfied.
type taskRunStoreWithTask struct{}

func (taskRunStoreWithTask) Upsert(*models.TaskRun) error { return nil }
func (taskRunStoreWithTask) SaveStatus(uuid.UUID, runnerapi.TaskRunStatusSummary) error {
	return nil
}
func (taskRunStoreWithTask) GetByRunAndTaskName(_ uuid.UUID, name string) (*models.TaskRun, error) {
	return &models.TaskRun{TaskName: name, Type: runnerapi.TaskTypeBuild}, nil
}
func (taskRunStoreWithTask) ListByPipelineRunID(uuid.UUID) ([]models.TaskRun, error) {
	return nil, nil
}

// controlService wires the in-memory run store with a recording dispatcher and
// a task store that resolves any task name.
func controlService(disp Dispatcher, run *models.PipelineRun) *PipelineRunService {
	rs := newFakePipelineRunStore()
	if run != nil {
		_ = rs.Create(run)
	}
	return &PipelineRunService{
		repo:         rs,
		taskRepo:     taskRunStoreWithTask{},
		dispatcher:   disp,
		dispatchRepo: newFakeDispatchStore(),
	}
}

// firstControlJob returns the single control job enqueued by the service under
// test; it fails the test when nothing was enqueued.
func firstControlJob(t *testing.T, svc *PipelineRunService) *models.DispatchJob {
	t.Helper()
	store := svc.dispatchRepo.(*fakeDispatchStore)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.jobs) == 0 {
		t.Fatal("no dispatch job enqueued")
	}
	for _, j := range store.jobs {
		return j
	}
	return nil
}

func TestCancelRunDispatchesCommand(t *testing.T) {
	disp := &controlDispatcher{}
	run := &models.PipelineRun{
		ID:          uuid.New(),
		TargetID:    uuid.New(),
		CRName:      "pr-1",
		CRNamespace: "sdp-runs",
		Phase:       runnerapi.PipelineRunRunning,
	}
	svc := controlService(disp, run)

	if err := svc.CancelRun(context.Background(), run.ID, "alice"); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	job := firstControlJob(t, svc)
	if job.Kind != models.DispatchKindCancel {
		t.Errorf("kind = %q, want cancel", job.Kind)
	}
	var p runnerapi.CancelPipelineRunPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		t.Fatalf("payload unmarshal: %v", err)
	}
	if p.PipelineRunName != "pr-1" || p.Namespace != "sdp-runs" {
		t.Errorf("payload = %+v, want name pr-1 ns sdp-runs", p)
	}
	if p.Operator != "alice" {
		t.Errorf("operator = %q, want alice", p.Operator)
	}
	// controlDispatcher.HasLocalConn=false：本副本不持连接 → 入队待 pump 投递
	if job.State != models.DispatchJobPending {
		t.Errorf("state = %q, want pending (connection-less replica enqueues)", job.State)
	}
}

func TestCancelRunRejectsTerminalRun(t *testing.T) {
	for _, phase := range []runnerapi.PipelineRunPhase{
		runnerapi.PipelineRunSucceeded,
		runnerapi.PipelineRunFailed,
		runnerapi.PipelineRunCancelled,
	} {
		disp := &controlDispatcher{}
		run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr", CRNamespace: "ns", Phase: phase}
		svc := controlService(disp, run)

		err := svc.CancelRun(context.Background(), run.ID, "alice")
		if !errors.Is(err, ErrRunTerminal) {
			t.Fatalf("phase %s: err = %v, want ErrRunTerminal", phase, err)
		}
		if disp.cancel != nil {
			t.Errorf("phase %s: a terminal run must not dispatch a cancel", phase)
		}
	}
}

func TestCancelRunOfflineTargetQueuesCommand(t *testing.T) {
	disp := &controlDispatcher{}
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr", CRNamespace: "ns", Phase: runnerapi.PipelineRunRunning}
	svc := controlService(disp, run)

	// 新契约（2026-12-10 控制指令收编 dispatch_jobs）：无连接副本不再报
	// ErrRunnerOffline（503），而是把 cancel 意图持久入队，由持有连接的
	// 副本经 pending-delivery pump 投递——多副本控制面路由缺口在产品侧收口。
	if err := svc.CancelRun(context.Background(), run.ID, "alice"); err != nil {
		t.Fatalf("CancelRun = %v, want nil (queued, not 503)", err)
	}
	job := firstControlJob(t, svc)
	if job.Kind != models.DispatchKindCancel || job.State != models.DispatchJobPending {
		t.Errorf("job = kind %q state %q, want cancel/pending", job.Kind, job.State)
	}
}

func TestRerunTaskDispatchesCommand(t *testing.T) {
	disp := &controlDispatcher{}
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr-9", Phase: runnerapi.PipelineRunFailed}
	svc := controlService(disp, run)

	if err := svc.RerunTask(context.Background(), run.ID, "build", "bob"); err != nil {
		t.Fatalf("RerunTask: %v", err)
	}
	job := firstControlJob(t, svc)
	if job.Kind != models.DispatchKindRerun {
		t.Errorf("kind = %q, want rerun", job.Kind)
	}
	var p runnerapi.RerunTaskPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		t.Fatalf("payload unmarshal: %v", err)
	}
	if p.PipelineRunName != "pr-9" || p.TaskName != "build" || p.Operator != "bob" {
		t.Errorf("payload = %+v", p)
	}
}

func TestRerunTaskRejectsUnknownTask(t *testing.T) {
	svc := &PipelineRunService{
		repo:       newFakePipelineRunStore(),
		taskRepo:   fakeTaskRunStore{}, // resolves nothing -> gorm.ErrRecordNotFound
		dispatcher: &controlDispatcher{},
	}
	run := &models.PipelineRun{ID: uuid.New(), TargetID: uuid.New(), CRName: "pr"}
	_ = svc.repo.Create(run)

	err := svc.RerunTask(context.Background(), run.ID, "ghost", "bob")
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("err = %v, want wrapped gorm.ErrRecordNotFound", err)
	}
}
