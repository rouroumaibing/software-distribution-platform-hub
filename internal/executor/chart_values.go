package executor

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/middleware"
)

// chart-values: the machine route a Build-task Job container calls to hand
// back the values.yaml it extracted from the version package it just built.
// The defaults belong to the package, so they are stored component-scoped
// (one row per component, replaced on every successful build) and every
// environment of the component renders against the same document.
//
// Auth rides the per-run token chain exactly like exec-callback:
//
//	auth.Middleware (prefix-routed verifier) → RunTokenScopeGuard (path
//	allow-list) → this handler (re-verifies runID match, then resolves the
//	component from the run — never from the request body).
//
// The container can only ever write the defaults of the component its own
// run belongs to; it has no way to name another component.

// ChartValuesPath is the machine route (registered on the api group and
// allow-listed in RunTokenScopeGuard + RunnerFlowWhitelist).
const ChartValuesPath = "/api/v1/runs/:id/chart-values"

// ChartValuesRequest is the PUT body: the values.yaml of the built package
// as a JSON object (YAML decoded by the caller), plus the package identity
// for the source columns.
type ChartValuesRequest struct {
	Values       json.RawMessage `json:"values"`
	Source       string          `json:"source,omitempty"`
	ChartName    string          `json:"chartName,omitempty"`
	ChartVersion string          `json:"chartVersion,omitempty"`
}

// RunComponentResolver resolves a run to its owning component.
type RunComponentResolver interface {
	ComponentOfRun(runID uuid.UUID) (uuid.UUID, error)
}

// ChartValuesSink is the write surface: replace the component's defaults.
type ChartValuesSink interface {
	UpsertChartValues(componentID uuid.UUID, values json.RawMessage, source, chartName, chartVersion string, runID *uuid.UUID) error
}

// ChartValuesHandler serves PUT /api/v1/runs/:id/chart-values.
type ChartValuesHandler struct {
	runs RunComponentResolver
	sink ChartValuesSink
}

func NewChartValuesHandler(runs RunComponentResolver, sink ChartValuesSink) *ChartValuesHandler {
	return &ChartValuesHandler{runs: runs, sink: sink}
}

// Handle godoc
// @Summary Upload the chart defaults extracted from a built version package
// @Description Machine endpoint called by a Build-task Job container with its per-run token. Stores the package's values.yaml as the component's current chart defaults (component-scoped, replaced on every successful build). The component is resolved from the run; the body cannot name one.
// @Tags runs
// @Accept json
// @Produce json
// @Param id path string true "Run ID (UUID)"
// @Param body body executor.ChartValuesRequest true "Chart values"
// @Success 204 "No Content"
// @Failure 400 {object} common.Envelope
// @Failure 401 {object} common.Envelope
// @Failure 404 {object} common.Envelope
// @Failure 500 {object} common.Envelope
// @Router /runs/{id}/chart-values [put]
func (h *ChartValuesHandler) Handle(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(errors.New("bad run id")))
		return
	}
	// Defence in depth: the scope guard already restricts run tokens to this
	// path; the id must also match the token's own run.
	rt := middleware.CurrentRunToken(c)
	if rt == nil || rt.RunID != id.String() {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "run token does not cover this run"})
		return
	}

	var req ChartValuesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.AbortWithError(c, common.ErrBadRequest.WithError(errors.New("bad body")))
		return
	}
	if len(req.Values) == 0 {
		common.AbortWithError(c, common.ErrBadRequest.WithError(errors.New("values 必填")))
		return
	}

	componentID, err := h.runs.ComponentOfRun(id)
	if err != nil {
		if errors.Is(err, common.ErrResourceNotFound) {
			common.AbortWithError(c, common.ErrNotFound.WithError(errors.New("unknown run")))
			return
		}
		common.AbortWithError(c, common.ErrInternal.WithError(err))
		return
	}

	if err := h.sink.UpsertChartValues(componentID, req.Values, req.Source, req.ChartName, req.ChartVersion, &id); err != nil {
		common.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
