package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/service"
)

// TargetHandler serves the targets CRUD. The runner registration/management
// surface (enroll-token / join-bundle / install / upgrade / runner-instances)
// was retired with the in-hub executor (RUNNER-INHUB ruling 2): targets are
// now pure connection records (kubeconfig / ssh) consumed by the executor.
type TargetHandler struct {
	svc *service.TargetService
}

func NewTargetHandler(svc *service.TargetService) *TargetHandler { return &TargetHandler{svc: svc} }

func (h *TargetHandler) RegisterRoutes(rg *gin.RouterGroup) {
	common.RegisterCRUD[models.Target](rg, "/targets", h.svc)
	rg.GET("/targets", h.List)
}

func (h *TargetHandler) List(c *gin.Context) {
	p := common.ParsePagination(c)
	items, total, err := h.svc.List(p)
	if err != nil {
		common.Fail(c, http.StatusInternalServerError, err)
		return
	}
	common.OKPaged(c, items, total, p)
}
