package handler

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	permmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/service"
)

// ApprovalCenterHandler serves the approval center reads (ui-12 §5.1) and
// the per-component approval-policy CRUD (决策 #4). Policy rows are
// component-scoped; the environment-override rows are config-plane only
// until run↔environment linkage lands (documented limitation).
// ComponentPermissionChecker is the component-scoped counterpart of
// middleware.PlatformPermissionChecker (satisfied by *service.BindingService).
type ComponentPermissionChecker interface {
	HasPermission(componentID uuid.UUID, subject string, groups []string, permission string) (bool, error)
}

type ApprovalCenterHandler struct {
	svc *service.PipelineRunService
	// perm gates the unassigned pending pool behind approval:approve; nil
	// (unwired in tests) keeps the login-only behavior of the scoped group.
	perm middleware.PlatformPermissionChecker
	// componentPerm resolves the same approval:approve action at component
	// scope — that is where built-in approver/admin roles carry it.
	componentPerm ComponentPermissionChecker
}

func NewApprovalCenterHandler(svc *service.PipelineRunService) *ApprovalCenterHandler {
	return &ApprovalCenterHandler{svc: svc}
}

// SetPermissionChecker wires the platform permission check used to narrow the
// pending view for callers without approval:approve.
func (h *ApprovalCenterHandler) SetPermissionChecker(p middleware.PlatformPermissionChecker) {
	h.perm = p
}

// SetComponentPermissionChecker wires the component-scoped check for the
// unassigned pending pool (pipeline:approval:approve is a component action).
func (h *ApprovalCenterHandler) SetComponentPermissionChecker(p ComponentPermissionChecker) {
	h.componentPerm = p
}

// List is GET /approvals?view=pending|initiated|decided — subject = 登录态.
func (h *ApprovalCenterHandler) List(c *gin.Context) {
	subject, _ := middleware.CurrentSubject(c)
	view := c.DefaultQuery("view", "pending")
	limit := 0
	if v := c.Query("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	lv := service.ListCenterView{View: view, Subject: subject, Limit: limit}
	// 未指派池只对持有 approval:approve 的主体开放：未指派审批是审批人的
	// 认领队列，不是公开数据；无审批权的登录用户的 pending 视图收窄为
	// "指派给我的行"。initiated / decided 本就按主体过滤，无需门控。
	if view == "pending" && (h.perm != nil || h.componentPerm != nil) {
		groups := middleware.AuthzGroups(c)
		lv.CanApprove = func(componentID uuid.UUID) bool {
			if h.componentPerm != nil {
				allowed, err := h.componentPerm.HasPermission(componentID, subject, groups, permmodels.ActionApprovalApprove)
				if err == nil && allowed {
					return true
				}
			}
			if h.perm != nil {
				allowed, err := h.perm.HasPlatformPermission(nil, subject, groups, permmodels.ActionApprovalApprove)
				return err == nil && allowed
			}
			return false
		}
	}
	items, err := h.svc.ApprovalCenter(lv)
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	common.OK(c, items)
}

// ListPolicies is GET /components/:id/approval-policies.
func (h *ApprovalCenterHandler) ListPolicies(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	items, err := h.svc.GetApprovalPolicies(componentID)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, items)
}

// UpsertPolicy is PUT /components/:id/approval-policies.
func (h *ApprovalCenterHandler) UpsertPolicy(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var in struct {
		EnvironmentID  *uuid.UUID      `json:"environmentId,omitempty"`
		Mode           string          `json:"mode"`
		MinApprovals   int             `json:"minApprovals,omitempty"`
		Assignees      json.RawMessage `json:"assignees,omitempty"`
		TimeoutSeconds int             `json:"timeoutSeconds,omitempty"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	assignees := ""
	if len(in.Assignees) > 0 {
		assignees = string(in.Assignees)
	}
	p := &models.ApprovalPolicy{
		ComponentID:    componentID,
		EnvironmentID:  in.EnvironmentID,
		Mode:           in.Mode,
		MinApprovals:   in.MinApprovals,
		Assignees:      assignees,
		TimeoutSeconds: in.TimeoutSeconds,
	}
	subject, _ := middleware.CurrentSubject(c)
	if err := h.svc.UpsertApprovalPolicy(p, subject); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	common.OK(c, p)
}
