package handler

import (
	"sort"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// ActionVocabularyHandler exposes the action vocabulary the role validators
// enforce. Custom roles (platform_roles / component_roles) must name actions
// from this set; until the set was readable, clients hard-coded it and drifted
// from the hub every time an action was added (console#6: the role form's
// placeholder suggested `platform:role:*`, which the validator rejects).
//
// Read-only, no sensitive data: action names are the public RBAC contract.
type ActionVocabularyHandler struct{}

func NewActionVocabularyHandler() *ActionVocabularyHandler { return &ActionVocabularyHandler{} }

func (h *ActionVocabularyHandler) RegisterRoutes(rg *gin.RouterGroup) {
	rg.GET("/permissions/actions", h.List)
}

// ActionVocabularyItem is one vocabulary entry: the exact action plus the
// "service:resource" scope a wildcard form (`svc:res:*`) would expand against.
type ActionVocabularyItem struct {
	Action string `json:"action"`
	Scope  string `json:"scope"`
	// Wildcard reports whether `scope + ":*"` is accepted by the validator.
	// Every scope in KnownActionScopes() accepts it, so this is true for all
	// rows today; the field exists so clients need not re-derive the rule.
	Wildcard bool `json:"wildcard"`
}

func (h *ActionVocabularyHandler) List(c *gin.Context) {
	scopes := models.KnownActionScopes()
	actions := models.KnownActions()
	out := make([]ActionVocabularyItem, 0, len(actions))
	for a := range actions {
		scope := a
		if i := strings.LastIndexByte(a, ':'); i > 0 {
			scope = a[:i]
		}
		_, scoped := scopes[scope]
		out = append(out, ActionVocabularyItem{Action: a, Scope: scope, Wildcard: scoped})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Action < out[j].Action })
	common.OK(c, out)
}
