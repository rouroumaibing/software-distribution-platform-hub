package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	permhandler "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/handler"
)

var errGroupRequired = errors.New("serviceGroupId 必填且必须是合法 uuid")

// VariableGroupHandler serves the shared variable-group API (ui-12 §5.3,
// N-26): service-group-scope group CRUD + component bindings. Group entries
// are plaintext variables only — secrets stay in credentials.
type VariableGroupHandler struct {
	svc       *service.VariableGroupService
	admin     permhandler.ParentAdminChecker
	pc        middleware.PlatformPermissionChecker
	orgAdmins func(*gin.Context) ([]uuid.UUID, error)
	// groupOf resolves a variable group to its owning service group. The
	// production wiring is svc.Get; tests inject a stub so the guard can be
	// exercised without a database.
	groupOf func(uuid.UUID) (uuid.UUID, error)
}

// NewVariableGroupHandler wires the group CRUD plus the parent-admin guard
// for PUT/DELETE: the owner of a service group (org admin, group admin or
// platform iam:user:manage) may edit or delete the groups under it, matching
// what POST /variable-groups already allows via DomainWriteGuard.
func NewVariableGroupHandler(
	svc *service.VariableGroupService,
	admin permhandler.ParentAdminChecker,
	pc middleware.PlatformPermissionChecker,
	orgAdmins func(*gin.Context) ([]uuid.UUID, error),
) *VariableGroupHandler {
	h := &VariableGroupHandler{svc: svc, admin: admin, pc: pc, orgAdmins: orgAdmins}
	h.groupOf = func(id uuid.UUID) (uuid.UUID, error) {
		row, err := svc.Get(id)
		if err != nil {
			return uuid.Nil, err
		}
		return row.ServiceGroupID, nil
	}
	return h
}

// requireParentOf is the PUT/DELETE guard: resolve the variable group's
// service group and require parent-admin on it. On rejection the response is
// already written; the caller just returns false.
func (h *VariableGroupHandler) requireParentOf(c *gin.Context, rawID string) bool {
	id, err := uuid.Parse(rawID)
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return false
	}
	groupID, err := h.groupOf(id)
	if err != nil {
		common.AbortWithError(c, err)
		return false
	}
	return permhandler.RequireParentAdmin(c, h.admin, h.pc, h.orgAdmins, "service_group", groupID)
}

func (h *VariableGroupHandler) RegisterRoutes(rg *gin.RouterGroup) {
	// 通配符必须叫 :id：gin 禁止同一路径段出现两个通配符名，:groupId 会触发
	// addRoute panic，hub 启动即崩。变量组挂在服务群下（§2.4）。
	rg.GET("/service-groups/:id/variable-groups", h.ListByServiceGroup)
	rg.POST("/variable-groups", h.Create)
	rg.PUT("/variable-groups/:id", h.Update)
	rg.DELETE("/variable-groups/:id", h.Delete)
	rg.DELETE("/variable-group-bindings/:id", h.Unbind)
}

func (h *VariableGroupHandler) ListByServiceGroup(c *gin.Context) {
	groupID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	rows, err := h.svc.ListByServiceGroup(groupID)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, rows)
}

func (h *VariableGroupHandler) Create(c *gin.Context) {
	var in models.VariableGroup
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if in.ServiceGroupID == uuid.Nil {
		common.Fail(c, http.StatusBadRequest, errGroupRequired)
		return
	}
	by, _ := middleware.CurrentSubject(c)
	if err := h.svc.Create(&in, by); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.EchoCreated(c, h.svc, &in)
}

func (h *VariableGroupHandler) Update(c *gin.Context) {
	if !h.requireParentOf(c, c.Param("id")) {
		return
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var in models.VariableGroup
	if err := json.Unmarshal(raw, &in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Update(id, &in, present); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.EchoUpdated(c, h.svc, id, &in)
}

func (h *VariableGroupHandler) Delete(c *gin.Context) {
	if !h.requireParentOf(c, c.Param("id")) {
		return
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Delete(id); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *VariableGroupHandler) ListBindings(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	rows, err := h.svc.ListBindings(componentID)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, rows)
}

// BindRequest is the body of the bind endpoint.
type BindRequest struct {
	GroupID  uuid.UUID `json:"groupId"`
	Priority int       `json:"priority"`
}

func (h *VariableGroupHandler) Bind(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	var in BindRequest
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if in.GroupID == uuid.Nil {
		common.Fail(c, http.StatusBadRequest, errGroupRequired)
		return
	}
	by, _ := middleware.CurrentSubject(c)
	if err := h.svc.Bind(componentID, in.GroupID, in.Priority, by); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OK(c, gin.H{"bound": true})
}

func (h *VariableGroupHandler) Unbind(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	if err := h.svc.Unbind(id); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	c.Status(http.StatusNoContent)
}
