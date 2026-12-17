package service

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// AutoTimeoutApprover is the identity recorded on approvals the sweep closed.
// 用一个**可识别的系统主体**而不是"某个管理员"：审计里必须能区分"人批的"与
// "超时自动关的"，否则超时会被误读成人做过决定。
const AutoTimeoutApprover = "system:approval-timeout"

// DefaultPendingApprovalScan bounds one sweep's scan so a backlog of pending
// approvals cannot turn the job into an unbounded query.
const DefaultPendingApprovalScan = 500

// ApprovalExpired is the **pure** timeout predicate (B-11 审批超时 / Epic 8).
//
// 语义刻意收窄：
//   - timeoutSeconds <= 0 表示"无限期等待"（runnerapi.ApprovalConfig 的契约就是
//     这样写的），**不**视为立即超时 —— 否则未配置超时的老流水线会被整批关掉；
//   - 边界取严格大于：恰好等于时限的那一刻不算超时，避免因时钟抖动在临界点反复。
func ApprovalExpired(createdAt time.Time, timeoutSeconds int, now time.Time) bool {
	if timeoutSeconds <= 0 {
		return false
	}
	return now.After(createdAt.Add(time.Duration(timeoutSeconds) * time.Second))
}

// HasApprovalGate reports whether a materialized spec contains at least one
// Approval task. Pure — 生产强审批（B-11）与审批超时共用这一个判定。
func HasApprovalGate(tasks []runnerapi.PipelineTaskSpec) bool {
	for _, t := range tasks {
		if t.Type == runnerapi.TaskTypeApproval {
			return true
		}
	}
	return false
}

// approvalTimeoutFor resolves the timeout declared by the approval task that
// taskRunID belongs to. It walks run → pipeline → stages → templates because
// the value lives on the **template** (approval_config.timeoutSeconds) while
// the pending decision lives on the run's task row.
//
// 返回 0 = 该任务没配超时（无限期等待），调用方据此跳过。
func (s *PipelineRunService) approvalTimeoutFor(run *models.PipelineRun, taskRunID uuid.UUID) (string, int, error) {
	tasks, err := s.taskRepo.ListByPipelineRunID(run.ID)
	if err != nil {
		return "", 0, err
	}
	var taskName string
	for _, tr := range tasks {
		if tr.ID == taskRunID {
			taskName = tr.TaskName
			break
		}
	}
	if taskName == "" {
		// 任务行不在（数据被清理 / 记录不完整）：没有可判定的时限，跳过。
		return "", 0, nil
	}

	stages, err := s.stageRepo.ListByPipelineID(run.PipelineID)
	if err != nil {
		return taskName, 0, err
	}
	for _, st := range stages {
		templates, terr := s.taskTemplateRepo.ListByStageID(st.ID)
		if terr != nil {
			return taskName, 0, terr
		}
		for _, tpl := range templates {
			if tpl.Name != taskName {
				continue
			}
			if len(tpl.ApprovalConfig) == 0 {
				return taskName, 0, nil
			}
			var ac runnerapi.ApprovalConfig
			if jerr := json.Unmarshal(tpl.ApprovalConfig, &ac); jerr != nil {
				// 配置坏了不等于"没配超时"：返回错误让调用方记日志并跳过，
				// 而不是静默按 0 处理（那会让一条损坏的配置永久挂着）。
				return taskName, 0, jerr
			}
			return taskName, int(ac.TimeoutSeconds), nil
		}
	}
	return taskName, 0, nil
}

// SweepApprovalTimeouts auto-closes approvals whose task declared a timeout and
// whose age exceeds it, returning how many were closed.
//
// 关单顺序与理由：
//  1. **先以 Pending CAS 占坑**（ClaimDecision），再下发拒绝命令。占坑让 sweep
//     与人工决定互斥——谁先写入谁拥有该行，输家的写入落在零行上；runner 因此
//     永远不会同时收到"人工 approve + 系统 auto-reject"两份冲突指令。
//  2. 占坑成功但下发失败（target 离线）时**释放占坑**回 Pending，下一轮重试；
//     释放谓词带 status+approver 守卫，人工决定已接管时释放是 no-op。
//  3. 不在这里直接改 `pipeline_runs.phase`：运行相位由 runner 的 MessageStatusUpdate
//     回流后经 ApplyStatus 落库，hub 抢先写会与之互相覆盖。
func (s *PipelineRunService) SweepApprovalTimeouts(ctx context.Context, now time.Time) (int, error) {
	if s.approvalRepo == nil {
		return 0, nil
	}
	pending, err := s.approvalRepo.ListPending(DefaultPendingApprovalScan)
	if err != nil {
		return 0, err
	}
	closed := 0
	for _, pa := range pending {
		if pa.TaskRunID == nil {
			continue
		}
		run, rerr := s.repo.GetByID(pa.RunID)
		if rerr != nil {
			applog.Warnf("approval-timeout: run %s not found for approval %s: %v", pa.RunID, pa.ID, rerr)
			continue
		}
		taskName, timeoutSeconds, terr := s.approvalTimeoutFor(run, *pa.TaskRunID)
		if terr != nil {
			applog.Warnf("approval-timeout: cannot resolve timeout for run %s task %q: %v", run.ID, taskName, terr)
			continue
		}
		if taskName == "" || !ApprovalExpired(pa.CreatedAt, timeoutSeconds, now) {
			continue
		}

		claim, canClaim := s.approvalRepo.(approvalClaimStore)
		if canClaim {
			rows, cerr := claim.ClaimDecision(pa.ID, "Cancelled", AutoTimeoutApprover,
				"auto-closed: approval timed out without a decision", now)
			if cerr != nil {
				applog.Warnf("approval-timeout: claim failed for approval %s: %v", pa.ID, cerr)
				continue
			}
			if rows == 0 {
				continue // 人工决定先到：该行归人工决定所有
			}
		} else {
			// Legacy store without the claim capability: record then enqueue
			// (the legacy race window stays, but no writer here corrupts data).
			decidedAt := now
			pa.Status = "Cancelled"
			pa.Approver = AutoTimeoutApprover
			pa.DecidedAt = &decidedAt
			pa.DecisionComment = "auto-closed: approval timed out without a decision"
			if uerr := s.approvalRepo.Update(&pa); uerr != nil {
				applog.Warnf("approval-timeout: failed to record timeout for approval %s: %v", pa.ID, uerr)
				continue
			}
		}

		// HUB-CONTROL-PLANE: on the executor track there is no runner to relay
		// a rejection to. The claim above already stamped a non-Approved
		// decision onto the approval row; advance() makes the hub orchestrator
		// read ApprovalDecided && !Approved and terminate the whole run (ruling
		// A). No control Job is created on this track — the hub IS the state
		// machine. A failed advance releases the claim so the next sweep can
		// retry (mirrors the legacy enqueue-failure release below).
		if s.execEnabled {
			if aerr := s.advance(ctx, run.ID); aerr != nil {
				applog.Warnf("approval-timeout: hub advance failed for run %s task %q: %v", run.ID, taskName, aerr)
				if canClaim {
					if rerr := claim.ReleaseAutoClaim(pa.ID, AutoTimeoutApprover); rerr != nil {
						applog.Warnf("approval-timeout: claim release failed for approval %s: %v", pa.ID, rerr)
					}
				}
				continue
			}
			closed++
			applog.Infof("approval-timeout: auto-rejected run %s task %q (timeout=%ds, age=%s) [hub-side]",
				run.ID, taskName, timeoutSeconds, now.Sub(pa.CreatedAt).Truncate(time.Second))
			continue
		}

		payload := &runnerapi.ApproveTaskPayload{
			PipelineRunName: run.CRName,
			TaskName:        taskName,
			Approver:        AutoTimeoutApprover,
			Rejected:        true,
		}
		// Durable queue: an offline target no longer defers the timeout — the
		// auto-reject waits in Postgres and the connection-owning replica's
		// pump delivers it on reconnect.
		if derr := s.enqueueControlJob(ctx, run, models.DispatchKindApprove, payload); derr != nil {
			applog.Warnf("approval-timeout: enqueue failed for run %s task %q: %v", run.ID, taskName, derr)
			if canClaim {
				if rerr := claim.ReleaseAutoClaim(pa.ID, AutoTimeoutApprover); rerr != nil {
					applog.Warnf("approval-timeout: claim release failed for approval %s: %v", pa.ID, rerr)
				}
			}
			continue
		}
		closed++
		applog.Infof("approval-timeout: auto-rejected run %s task %q (timeout=%ds, age=%s)",
			run.ID, taskName, timeoutSeconds, now.Sub(pa.CreatedAt).Truncate(time.Second))
	}
	return closed, nil
}

// RunApprovalTimeouts sweeps every interval until ctx is cancelled. A
// zero/negative interval disables the loop (returns at once).
//
// 与回收作业不同，这里**先等一个周期再扫**：启动瞬间就扫一遍没有收益（刚启动时
// 的挂起审批本来就是上一进程留下的），却会把启动路径拖长。
func (s *PipelineRunService) RunApprovalTimeouts(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.gated() {
				continue // standby 实例静默跳过，接管后自动恢复
			}
			if _, err := s.SweepApprovalTimeouts(ctx, time.Now()); err != nil {
				applog.Warnf("approval-timeout: sweep failed: %v", err)
			}
		}
	}
}
