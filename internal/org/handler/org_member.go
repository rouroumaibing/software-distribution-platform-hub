package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/service"
)

// OrgMemberHandler exposes the org membership relation API. Resource-creation
// endpoints never carry an org — the frontend picks the org on the page and
// persists the relation explicitly through these endpoints (hub owns the org
// dimension; Keycloak is identity-only).
type OrgMemberHandler struct{ svc *service.OrgMemberService }

func NewOrgMemberHandler(svc *service.OrgMemberService) *OrgMemberHandler {
	return &OrgMemberHandler{svc: svc}
}

// RegisterRoutes mounts the membership surface on the platform group
// (user:manage): binding a principal to an org is a management-plane action.
func (h *OrgMemberHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.POST("/org-memberships", h.Bind)
	rg.GET("/org-memberships", h.List)
	rg.DELETE("/org-memberships/:id", h.Unbind)
}

type bindMemberReq struct {
	OrgID       string `json:"orgId"`
	SubjectType string `json:"subjectType"`
	SubjectID   string `json:"subjectId"`
	Role        string `json:"role"`
}

func (h *OrgMemberHandler) Bind(c *gin.Context) {
	var in bindMemberReq
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	orgID, err := uuid.Parse(in.OrgID)
	if err != nil {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("orgId must be a uuid"))
		return
	}
	m, err := h.svc.Bind(&service.BindParams{
		OrgID:       orgID,
		SubjectType: in.SubjectType,
		SubjectID:   in.SubjectID,
		Role:        in.Role,
	})
	if err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	common.Created(c, m)
}

// List supports three modes: all memberships (no filter — the console
// directory page groups client-side), by org (?orgId=), and by subject
// (?subjectType=&subjectId=). All return the joined rows (org slug/name
// included) so the console renders without a second lookup.
func (h *OrgMemberHandler) List(c *gin.Context) {
	orgID := c.Query("orgId")
	subjectType := c.Query("subjectType")
	subjectID := c.Query("subjectId")
	switch {
	case orgID == "" && subjectType == "" && subjectID == "":
		rows, err := h.svc.ListAll()
		if err != nil {
			common.Fail(c, http.StatusInternalServerError, err)
			return
		}
		common.OK(c, rows)
	case orgID != "":
		id, err := uuid.Parse(orgID)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("orgId must be a uuid"))
			return
		}
		rows, err := h.svc.ListByOrg(id)
		if err != nil {
			common.Fail(c, http.StatusInternalServerError, err)
			return
		}
		common.OK(c, rows)
	default:
		if subjectType == "" || subjectID == "" {
			common.Fail(c, http.StatusBadRequest,
				common.ErrBadRequest.WithMessage("provide orgId, or subjectType + subjectId"))
			return
		}
		rows, err := h.svc.ListBySubject(subjectType, subjectID)
		if err != nil {
			common.Fail(c, http.StatusBadRequest, err)
			return
		}
		common.OK(c, rows)
	}
}

func (h *OrgMemberHandler) Unbind(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.Fail(c, http.StatusBadRequest, common.ErrBadRequest.WithMessage("id must be a uuid"))
		return
	}
	if err := h.svc.Unbind(id); err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	c.Status(http.StatusNoContent)
}
