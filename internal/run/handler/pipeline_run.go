package handler

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/repository"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/service"
)

type PipelineRunHandler struct{ svc *service.PipelineRunService }

func NewPipelineRunHandler(svc *service.PipelineRunService) *PipelineRunHandler {
	return &PipelineRunHandler{svc: svc}
}

// Run routes are registered individually in cmd/hub/main.go (the component-scoped
// block) rather than through a single RegisterRoutes: each one needs its own
// RequireResourceOwnership + RequirePermission wrapper, and this handler grew
// routes (stage-progress / logs / rollout control) that the old aggregate
// RegisterRoutes never listed (C-04 — the method was dead code and an outdated
// subset, so it was removed).

// Trigger godoc
// @Summary Trigger a pipeline run
// @Description Assembles a PipelineRunSpec from the pipeline's current stages/tasks and dispatches it to the named environment. Set environmentIds to fan the same trigger out to multiple environments (one independent run per environment).
// @Tags runs
// @Accept json
// @Produce json
// @Param pipelineId path string true "Pipeline ID (UUID)"
// @Param request body models.TriggerRequest true "Trigger request"
// @Success 201 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 409 {object} common.Envelope "No online target available (ERR.06409001); register or bring a target online"
// @Failure 500 {object} common.Envelope
// @Router /pipelines/{pipelineId}/runs [post]
func (h *PipelineRunHandler) Trigger(c *gin.Context) {
	pipelineID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var req models.TriggerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	// 身份快照由认证层注入（plans/INITIATED-BY-ME-2026-12-09.md §4.2）：请求体里的
	// triggeredBy 只作展示兜底，身份判定（「我发起的」/ 自审留痕）一律以服务端写入的
	// triggered_by_sub 为准 —— 客户端不可声明身份（公理 1），与审批决策 approver 的
	// 缺省取值同一手法。
	req.TriggeredBySub, _ = middleware.CurrentSubject(c)
	req.TriggeredByName = middleware.CurrentPreferredUsername(c)
	runs, err := h.svc.Trigger(pipelineID, &req)
	if err != nil {
		// AbortWithError 归一化错误：缺失/软删的 pipeline (gorm.ErrRecordNotFound)
		// 与明确的域错误都映射成正确状态码 (404 / 403 / 409 / 500)，而非一刀切 500
		// (run 触发路径未补齐项 #1)。409 = 无在线 target (ErrNoOnlineTarget, hub#94)。
		common.AbortWithError(c, err)
		return
	}
	common.Created(c, runs)
}

// Get godoc
// @Summary Get a pipeline run by ID
// @Tags runs
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Router /runs/{id} [get]
func (h *PipelineRunHandler) Get(c *gin.Context) {
	common.RespondOne(c, h.svc.Get, func(c *gin.Context, err error) {
		common.Fail(c, http.StatusNotFound, err)
	})
}

// ListByPipeline godoc
// @Summary List pipeline runs for a pipeline
// @Tags runs
// @Produce json
// @Param pipelineId path string true "Pipeline ID (UUID)"
// @Param page query int false "page (default 1)"
// @Param pageSize query int false "page size (default 20, max 100)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /pipelines/{pipelineId}/runs [get]
func (h *PipelineRunHandler) ListByPipeline(c *gin.Context) {
	pipelineID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	p := common.ParsePagination(c)
	items, total, err := h.svc.ListByPipeline(pipelineID, p)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OKPaged(c, items, total, p)
}

// ListAll godoc
// @Summary List pipeline runs across all pipelines (Run Center)
// @Tags runs
// @Produce json
// @Param phase query string false "filter by phase, e.g. Failed / Running / Succeeded"
// @Param componentId query string false "only runs whose pipeline belongs to this component"
// @Param createdAfter query string false "lower bound of the created-at window, RFC3339"
// @Param triggeredBy query string false "exact match on triggered_by"
// @Param assignee query string false "assignee=me: only runs whose approval is Pending and assigned to (or unassigned for) the caller; other values are rejected with 400"
// @Param page query int false "page (default 1)"
// @Param pageSize query int false "page size (default 20, max 100)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /runs [get]
func (h *PipelineRunHandler) ListAll(c *gin.Context) {
	f, ok := h.parseRunFilter(c)
	if !ok {
		return
	}
	p := common.ParsePagination(c)
	items, total, err := h.svc.ListAll(p, f)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OKPaged(c, items, total, p)
}

// Facets godoc
// @Summary Component facet for the Run Center filter bar
// @Tags runs
// @Produce json
// @Description Returns the distinct components that have at least one run matching the
// @Description same filter parameters as GET /runs (componentId itself is ignored). The
// @Description dropdown therefore offers exactly what the list can show.
// @Param phase query string false "filter by phase"
// @Param createdAfter query string false "lower bound of the created-at window, RFC3339"
// @Param triggeredBy query string false "exact match on triggered_by"
// @Param assignee query string false "assignee=me"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /runs/facets [get]
func (h *PipelineRunHandler) Facets(c *gin.Context) {
	f, ok := h.parseRunFilter(c)
	if !ok {
		return
	}
	items, err := h.svc.FacetComponents(f)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, gin.H{"items": items, "total": len(items)})
}

// parseRunFilter reads the query parameters shared by GET /runs and
// GET /runs/facets into a RunFilter, writing the 400 itself on bad input.
// Second return value is false when the response has already been written.
//
// Invalid values fail with 400 rather than degrading to "no filter": a
// silently-dropped filter returns a plausible-looking but wrongly scoped list.
func (h *PipelineRunHandler) parseRunFilter(c *gin.Context) (repository.RunFilter, bool) {
	var f repository.RunFilter
	// ?componentId= 是可选的第二维过滤（console 流水线列表的「最近运行」列靠它一次
	// 取回整组件的运行，再本地按 pipeline_id 分组）。
	if raw := c.Query("componentId"); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, err)
			return f, false
		}
		f.ComponentID = parsed
	}
	// ?createdAfter= 运行时间窗下界（RFC3339），支持 N-1 「运行时间窗过滤」。
	if raw := c.Query("createdAfter"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, fmt.Errorf("invalid createdAfter %q: want RFC3339, e.g. 2026-09-01T00:00:00Z", raw))
			return f, false
		}
		f.CreatedAfter = &t
	}
	// ?assignee=me（N-2 收口，plans/ASSIGNEE-ME-PENDING-APPROVAL-2026-12-09.md §4.1）：
	// 身份过滤只从 token 取主体，客户端不能指定他人（防越权查询）；非法值显式 400
	// 而非静默忽略 —— 静默会让"点了筛选没生效"伪装成成功。
	f.Assignee = c.Query("assignee")
	if f.Assignee != "" && f.Assignee != "me" {
		common.Fail(c, http.StatusBadRequest, fmt.Errorf("assignee only supports \"me\""))
		return f, false
	}
	if f.Assignee != "" {
		f.Subject, _ = middleware.CurrentSubject(c)
	}
	f.Phase = c.Query("phase")
	f.TriggeredBy = c.Query("triggeredBy")
	// 组织可见域（#2 收口）：ResolveOrgScope 已把主体的可见 org 集合注入 ctx。
	// 平台管理员（OrgScopeAll）= nil 即不过滤；普通用户 = 其 org id 集合
	// （空集 = 空列表）；中间件未挂载（装配遗漏）= fail closed 空可见域。
	if !middleware.OrgScopeAll(c) {
		ids, ok := middleware.OrgScopeIDs(c)
		if !ok {
			ids = []uuid.UUID{}
		}
		f.OrgIDs = ids
	}
	return f, true
}

// ListTasks godoc
// @Summary List tasks of a pipeline run
// @Tags runs
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /runs/{id}/tasks [get]
func (h *PipelineRunHandler) ListTasks(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	items, err := h.svc.ListTasks(id)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, items)
}

// Progress godoc
// @Summary Get a pipeline run's live progress (phase + per-task status)
// @Description Lightweight status endpoint for high-frequency console polling; returns the run phase and per-task status rows, not the full pipeline definition.
// @Tags runs
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Router /runs/{id}/progress [get]
func (h *PipelineRunHandler) Progress(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	run, tasks, err := h.svc.Progress(id)
	if err != nil {
		common.Fail(c, http.StatusNotFound, err)
		return
	}
	common.OK(c, gin.H{
		"phase":   run.Phase,
		"message": run.Message,
		"tasks":   tasks,
	})
}

// StageProgress godoc
// @Summary Per-stage progress of a pipeline run
// @Description Aggregated stage rows (name/sequence/executionMode/status/done/total) derived on read from the run's TaskRuns; feeds console §7.6 stage cards.
// @Tags runs
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Router /runs/{id}/stage-progress [get]
func (h *PipelineRunHandler) StageProgress(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	run, stages, err := h.svc.StageProgress(id)
	if err != nil {
		common.Fail(c, http.StatusNotFound, err)
		return
	}
	common.OK(c, gin.H{
		"run":    gin.H{"id": run.ID, "phase": run.Phase, "message": run.Message},
		"stages": stages,
	})
}

// Redispatch godoc
// @Summary Re-deliver a pipeline run's spec to its target
// @Description Re-enqueues a fresh dispatch job carrying the last payload for a run whose delivery is stuck (failed/dead) or unconfirmed. Succeeds even if the Runner is offline; the job is delivered on reconnect or by the sweeper. A run stuck in Failed is reset to Pending.
// @Tags runs
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /runs/{id}/redispatch [post]
func (h *PipelineRunHandler) Redispatch(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	job, err := h.svc.Redispatch(c.Request.Context(), id)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, job)
}

// GetLogs godoc
// @Summary Get a task's (or run-level) streamed logs for a pipeline run
// @Description Returns the ordered log chunks the hub persisted as a Runner streamed them over MessageLogChunk. Use the :name path param for a specific DAG task, or the /runs/:id/log variant for run-level output. Chunks are served in emission order.
// @Tags runs
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Param name path string true "Task name; the run-level log uses the bucket __run__"
// @Param page query int false "page (default 1)"
// @Param pageSize query int false "page size (default 20, max 1000)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Router /runs/{id}/tasks/{name}/log [get]
func (h *PipelineRunHandler) GetLogs(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	// :name comes from the /tasks/:name/log route; the /runs/:id/log route
	// has no :name, so fall back to the query param or the run-level bucket.
	taskName := c.Param("name")
	if taskName == "" {
		taskName = c.Query("task")
	}
	if taskName == "" {
		taskName = models.RunLevelLogBucket
	}
	// 日志块端点用独立上限：一次初载要能覆盖整个任务输出，钳到普通列表的
	// 100 会让 console 只看到前 100 行且无从察觉。
	p := common.ParseLogPagination(c)
	items, total, err := h.svc.GetLogs(id, taskName, p)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OKPaged(c, items, total, p)
}

// ApprovalDecisionRequest is the body of the approval gating endpoint.
type ApprovalDecisionRequest struct {
	// Approved is true to sign off, false to reject.
	Approved bool `json:"approved"`
	// Reason is free text for the audit trail (stored by the Runner).
	Reason string `json:"reason,omitempty"`
	// Ticket links the decision to a change ticket (ui-12 §4.4); it lands on
	// the hub audit row only (runner-side relay is a registered non-goal).
	Ticket string `json:"ticket,omitempty"`
}

// Approve relays an approver's decision for a paused Approval task to the
// Runner via the gateway. Approver defaults to the current user; the body
// may override it (e.g. for service accounts).
// Approve godoc
// @Summary Submit an approval decision for a paused Approval task
// @Description Relays an approver's decision to the Runner via the gateway. Approver defaults to the current user.
// @Tags runs
// @Accept json
// @Produce json
// @Param pipelineId path string true "Pipeline ID (UUID)"
// @Param runId path string true "Pipeline Run ID (UUID)"
// @Param taskName path string true "Task name awaiting approval"
// @Param request body ApprovalDecisionRequest true "Approval decision"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /pipelines/{pipelineId}/runs/{runId}/tasks/{taskName}/decision [post]
func (h *PipelineRunHandler) Approve(c *gin.Context) {
	pipelineID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	runID, err := uuid.Parse(c.Param("runId"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	taskName := c.Param("taskName")

	var req ApprovalDecisionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}

	// The recorded identity is the authenticated subject, never a body field:
	// an approver-supplied name would let any approval:approve holder sign
	// under someone else's identity and poison the audit trail. A missing
	// subject fails the request rather than recording an anonymous decision.
	approver, ok := middleware.CurrentSubject(c)
	if !ok {
		common.Fail(c, http.StatusUnauthorized, fmt.Errorf("approval decision requires an authenticated subject"))
		return
	}
	middleware.SetAuditReason(c, req.Reason, req.Ticket)

	if err := h.svc.Approve(c.Request.Context(), pipelineID, runID, taskName, req.Approved, approver); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, gin.H{"message": "approval decision dispatched", "taskName": taskName, "approved": req.Approved})
}

// RolloutControlRequest is the body of the rollout control endpoint.
type RolloutControlRequest struct {
	// Action is one of pause | promote | rollback.
	Action string `json:"action"`
	// Reason / Ticket are the structured high-risk-operation context (ui-12
	// §4.4): promote/rollback are gated on a mandatory reason in the console
	// and both fields land on the hub audit row.
	Reason string `json:"reason,omitempty"`
	Ticket string `json:"ticket,omitempty"`
}

// ControlRollout relays an operator's progressive-delivery command (pause /
// promote / rollback) for a Release task's Rollout to the Runner via the
// gateway. Operator defaults to the current user. ControlRollout godoc
// @Summary Send a pause/promote/rollback command to a Release task's Rollout
// @Description Relays the operator command to the Runner via the gateway; the resulting phase change streams back via status updates.
// @Tags runs
// @Accept json
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Param name path string true "Release task name"
// @Param request body RolloutControlRequest true "Rollout control command"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /runs/{id}/tasks/{name}/rollout [post]
func (h *PipelineRunHandler) ControlRollout(c *gin.Context) {
	runID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	taskName := c.Param("name")

	var req RolloutControlRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}

	// The recorded identity is the authenticated subject, never a body field:
	// an operator-supplied name would let any pipeline:trigger holder attribute
	// the command to someone else and poison the audit trail.
	operator, ok := middleware.CurrentSubject(c)
	if !ok {
		common.Fail(c, http.StatusUnauthorized, fmt.Errorf("rollout control requires an authenticated subject"))
		return
	}
	middleware.SetAuditReason(c, req.Reason, req.Ticket)

	if err := h.svc.ControlRollout(c.Request.Context(), runID, taskName, runnerapi.RolloutAction(req.Action), operator); err != nil {
		// A standby forwards the command to the master over the pod network
		// (hub#120c); only when forwarding is unavailable does it answer a
		// coded 409 naming the master (hub#119). Let the APIError's own status
		// through instead of the blanket 500 either way.
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, gin.H{"message": "rollout control dispatched", "taskName": taskName, "action": req.Action})
}

// Cancel godoc
// @Summary Cancel a running pipeline run
// @Description Asks the Runner owning the run to stop it: mark the PipelineRun Cancelled and tear down its in-flight TaskRuns. Only a Pending / Running / WaitingApproval run can be cancelled; a finished run returns 409. The new phase is recorded when the Runner streams its status update back.
// @Tags runs
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Failure 409 {object} common.Envelope
// @Router /runs/{id}/cancel [post]
func (h *PipelineRunHandler) Cancel(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	operator := ""
	if sub, ok := middleware.CurrentSubject(c); ok {
		operator = sub
	}
	if err := h.svc.CancelRun(c.Request.Context(), id, operator); err != nil {
		// AbortWithError normalizes: the service's coded ErrRunTerminal passes
		// through as 409 + reasons, a missing run maps to 404.
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, gin.H{"message": "cancel dispatched", "runId": id.String()})
}

// RerunTask godoc
// @Summary Re-run a single task of a pipeline run
// @Description Asks the Runner owning the run to reset one task (and, on the Runner, every downstream task that depends on it) so the DAG picks it up again — without re-dispatching the whole run. An optional JSON body {"useLatestConfig": true} re-reads the bound environment's current config and the pipeline's present definition instead of reusing the trigger-time spec; it is rejected (400) when the run has no bound environment config to refresh.
// @Tags runs
// @Accept json
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Param name path string true "Task name"
// @Param body body object false "Rerun options"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Failure 409 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /runs/{id}/tasks/{name}/rerun [post]
func (h *PipelineRunHandler) RerunTask(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(err))
		return
	}
	taskName := c.Param("name")
	operator := ""
	if sub, ok := middleware.CurrentSubject(c); ok {
		operator = sub
	}
	// Empty body = plain retry with the trigger-time config.
	var body struct {
		UseLatestConfig bool `json:"useLatestConfig"`
	}
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			common.AbortWithError(c, common.ErrBadRequest.WithError(err))
			return
		}
	}
	if err := h.svc.RerunTask(c.Request.Context(), id, taskName, operator, body.UseLatestConfig); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, gin.H{"message": "rerun dispatched", "runId": id.String(), "taskName": taskName, "useLatestConfig": body.UseLatestConfig})
}

// TaskAttempts godoc
// @Summary Archived generations of a pipeline-run task
// @Description Returns the immutable per-generation snapshots (one row per rerun) for one DAG node, oldest first. The live/current generation is NOT included — it is served by the normal task endpoints.
// @Tags runs
// @Produce json
// @Param id path string true "Pipeline Run ID (UUID)"
// @Param name path string true "Task name"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Router /runs/{id}/tasks/{name}/attempts [get]
func (h *PipelineRunHandler) TaskAttempts(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	attempts, err := h.svc.TaskAttempts(id, c.Param("name"))
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, gin.H{"attempts": attempts})
}
