package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
	permsvc "github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
)

// ProfileHandler exposes PUT /me/profile: an authenticated user edits their own
// display name and email. Same shape as PATHandler — the subject is always the
// token `sub`, the body carries no user id, so no extra permission action is
// needed beyond being logged in.
type ProfileHandler struct{ svc *permsvc.ProfileService }

func NewProfileHandler(svc *permsvc.ProfileService) *ProfileHandler { return &ProfileHandler{svc: svc} }

// Update godoc
//
//	@Summary	更新个人信息（姓名 / 邮箱，写回 Keycloak）
//	@Accept		json
//	@Param		body	body	service.ProfileUpdateInput	true	"姓名 + 邮箱"
//	@Success	200	{object}	common.Envelope
//	@Router		/me/profile [put]
func (h *ProfileHandler) Update(c *gin.Context) {
	var in permsvc.ProfileUpdateInput
	if err := c.ShouldBindJSON(&in); err != nil {
		common.Fail(c, http.StatusBadRequest, err)
		return
	}
	subject, _ := middleware.CurrentSubject(c)
	if err := h.svc.Update(subject, in); err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, gin.H{"updated": true})
}
