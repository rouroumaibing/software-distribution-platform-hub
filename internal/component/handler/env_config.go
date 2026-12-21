package handler

import (
	"encoding/json"
	"errors"
	"io"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/service"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

var (
	errEnvIDRequired  = errors.New("environmentId 必填：环境配置按 (组件, 环境) 定位")
	errVersionInvalid = errors.New("version 必须是正整数")
)

// EnvConfigHandler serves the per-environment values document API: the
// effective view (chart defaults ⊕ overrides, with overridden paths
// marked), the append-only save, the key-level diff between two versions,
// and the version history. Routes are component-scoped and mounted by
// cmd/hub/main.go behind the ResourceComponent permission gate.
type EnvConfigHandler struct {
	svc *service.EnvConfigService
}

func NewEnvConfigHandler(svc *service.EnvConfigService) *EnvConfigHandler {
	return &EnvConfigHandler{svc: svc}
}

// saveRequest is the PUT body: the full override set (replacing the
// previous one) plus the secret-reference map. A key removed from
// overrides goes back to the chart default on the next deploy.
type saveRequest struct {
	Overrides  json.RawMessage `json:"overrides"`
	SecretRefs json.RawMessage `json:"secretRefs"`
	Comment    string          `json:"comment"`
}

// Get godoc
// @Summary Effective values config of one environment
// @Description Returns the latest effective config for (component, environment): merged (chart defaults ⊕ overrides), overrides (only the keys explicitly set), chartValues (the chart defaults observed at the last deploy), secretRefs, overridden (dotted paths that carry an override) and the version meta. An environment with no saved config returns an empty version-0 view instead of 404.
// @Tags components
// @Produce json
// @Param id path string true "Component ID (UUID)"
// @Param envId path string true "Environment ID (UUID)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /components/{id}/env-configs/{envId} [get]
func (h *EnvConfigHandler) Get(c *gin.Context) {
	componentID, envID, ok := envScopeParams(c)
	if !ok {
		return
	}
	eff, err := h.svc.Get(componentID, envID)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, eff)
}

// chartValuesView is the GET /components/:id/chart-values body: the defaults
// document plus the package identity it came from. A component whose package
// has never been built yields an empty document with empty identity, not 404,
// so the console renders the defaults column before the first build.
type chartValuesView struct {
	Values       json.RawMessage `json:"values"`
	Source       string          `json:"source,omitempty"`
	ChartName    string          `json:"chartName,omitempty"`
	ChartVersion string          `json:"chartVersion,omitempty"`
	LastRunID    *uuid.UUID      `json:"lastRunId,omitempty"`
	UpdatedAt    string          `json:"updatedAt,omitempty"`
}

// GetChartValues godoc
// @Summary Chart defaults of a component's latest built package
// @Description Returns the values.yaml of the version package the component's latest successful Build produced, with the package identity (source, chart name/version, run). Component-scoped: every environment renders against this document. A component that has never been built returns an empty values object.
// @Tags components
// @Produce json
// @Param id path string true "Component ID (UUID)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /components/{id}/chart-values [get]
func (h *EnvConfigHandler) GetChartValues(c *gin.Context) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(errors.New("bad component id")))
		return
	}
	rec, err := h.svc.ChartValuesRecord(componentID)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	view := chartValuesView{Values: json.RawMessage(`{}`)}
	if rec != nil {
		view = chartValuesView{
			Values:       json.RawMessage(rec.Values),
			Source:       rec.Source,
			ChartName:    rec.ChartName,
			ChartVersion: rec.ChartVersion,
			LastRunID:    rec.LastRunID,
			UpdatedAt:    rec.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
		}
	}
	common.OK(c, view)
}

// GetVersion godoc
// @Summary One pinned version of an environment's values config
// @Description Returns the effective config as of a specific version — the view a run pinned to that version launched with.
// @Tags components
// @Produce json
// @Param id path string true "Component ID (UUID)"
// @Param envId path string true "Environment ID (UUID)"
// @Param version path int true "Version number (1-based)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /components/{id}/env-configs/{envId}/versions/{version} [get]
func (h *EnvConfigHandler) GetVersion(c *gin.Context) {
	componentID, envID, ok := envScopeParams(c)
	if !ok {
		return
	}
	version, err := strconv.Atoi(c.Param("version"))
	if err != nil || version <= 0 {
		common.AbortWithError(c, common.ErrBadRequest.WithError(errVersionInvalid))
		return
	}
	eff, err := h.svc.GetVersion(componentID, envID, version)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, eff)
}

// ListVersions godoc
// @Summary Version history of an environment's values config
// @Description Returns the append-only version rows (version, comment, createdBy, createdAt) newest-first.
// @Tags components
// @Produce json
// @Param id path string true "Component ID (UUID)"
// @Param envId path string true "Environment ID (UUID)"
// @Param limit query int false "Max rows (default 50)"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /components/{id}/env-configs/{envId}/versions [get]
func (h *EnvConfigHandler) ListVersions(c *gin.Context) {
	componentID, envID, ok := envScopeParams(c)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	rows, err := h.svc.ListVersions(componentID, envID, limit)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, rows)
}

// Save godoc
// @Summary Save the override set of one environment
// @Description Replaces the environment's override set and appends a new version. Body: overrides (the full explicit key set; a key omitted here reverts to its chart default on the next deploy), secretRefs (key → {ref, secret, key}; secret values never enter overrides) and an optional comment. Saving a set identical to the latest version is a no-op that returns the existing version.
// @Tags components
// @Accept json
// @Produce json
// @Param id path string true "Component ID (UUID)"
// @Param envId path string true "Environment ID (UUID)"
// @Param body body object true "Overrides + secret refs"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /components/{id}/env-configs/{envId} [put]
func (h *EnvConfigHandler) Save(c *gin.Context) {
	componentID, envID, ok := envScopeParams(c)
	if !ok {
		return
	}
	var in saveRequest
	if err := c.ShouldBindJSON(&in); err != nil {
		if !errors.Is(err, io.EOF) {
			common.AbortWithError(c, common.ErrBadRequest.WithError(err))
			return
		}
	}
	by := operator(c)
	eff, err := h.svc.Save(componentID, envID, in.Overrides, in.SecretRefs, in.Comment, by)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, eff)
}

// Diff godoc
// @Summary Key-level diff between two versions
// @Description Flattens both versions' merged views and reports added / removed / modified keys. Secret-backed keys are compared by reference and rendered as "<secret> <ref>", never as plaintext.
// @Tags components
// @Produce json
// @Param id path string true "Component ID (UUID)"
// @Param envId path string true "Environment ID (UUID)"
// @Param from query int true "Base version"
// @Param to query int true "Target version"
// @Success 200 {object} common.Envelope
// @Failure 400 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /components/{id}/env-configs/{envId}/diff [get]
func (h *EnvConfigHandler) Diff(c *gin.Context) {
	componentID, envID, ok := envScopeParams(c)
	if !ok {
		return
	}
	from, err1 := strconv.Atoi(c.Query("from"))
	to, err2 := strconv.Atoi(c.Query("to"))
	if err1 != nil || err2 != nil || from <= 0 || to <= 0 {
		common.AbortWithError(c, common.ErrBadRequest.WithError(errors.New("from/to 必须是正整数版本号")))
		return
	}
	d, err := h.svc.Diff(componentID, envID, from, to)
	if err != nil {
		common.AbortWithError(c, err)
		return
	}
	common.OK(c, d)
}

// envScopeParams parses the component id (path) and environment id (path
// segment after the component scope). Both must be valid uuids.
func envScopeParams(c *gin.Context) (componentID, envID uuid.UUID, ok bool) {
	componentID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(errors.New("组件 id 非法")))
		return uuid.Nil, uuid.Nil, false
	}
	envID, err = uuid.Parse(c.Param("envId"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(errEnvIDRequired))
		return uuid.Nil, uuid.Nil, false
	}
	return componentID, envID, true
}

// operator reads the caller's RBAC subject for CreatedBy attribution.
func operator(c *gin.Context) *string {
	if sub, ok := middleware.CurrentSubject(c); ok && sub != "" {
		return &sub
	}
	return nil
}
