package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"

	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// resourcesTemplate is a Build template with the NOT NULL JSON columns
// populated (templateToTaskSpec decodes them unconditionally) and only the
// Resources column varying.
func resourcesTemplate(raw datatypes.JSON) *pipelinemodels.PipelineTaskTemplate {
	return &pipelinemodels.PipelineTaskTemplate{
		Name:       "heavy",
		Type:       runnerapi.TaskTypeBuild,
		Resources:  raw,
		ScriptArgs: datatypes.JSON(`[]`),
		Command:    datatypes.JSON(`[]`),
		Args:       datatypes.JSON(`[]`),
		Produces:   datatypes.JSON(`[]`),
		Consumes:   datatypes.JSON(`[]`),
	}
}

// hub#106 S3: task-level resources stored on the template must reach the
// runner-facing spec; an unset column must stay a nil pointer (omitted on the
// wire, "apply platform default" on the exec side).
func TestTemplateToTaskSpec_ResourcesPassThrough(t *testing.T) {
	spec, err := templateToTaskSpec(resourcesTemplate(datatypes.JSON(`{"requests":{"cpu":"1500m","memory":"2Gi"},"limits":{"cpu":"3","memory":"4Gi"}}`)), nil)
	require.NoError(t, err)
	require.NotNil(t, spec.Resources)
	require.Equal(t, "1500m", spec.Resources.Requests.Cpu().String())
	require.Equal(t, "4Gi", spec.Resources.Limits.Memory().String())
}

func TestTemplateToTaskSpec_ResourcesUnsetStaysNil(t *testing.T) {
	for _, raw := range []datatypes.JSON{nil, []byte("null"), []byte("")} {
		spec, err := templateToTaskSpec(resourcesTemplate(raw), nil)
		require.NoError(t, err)
		require.Nil(t, spec.Resources, "raw %q must decode to nil", string(raw))
	}
}

// A damaged column must fail the conversion with the task named, the same
// way a bad retryPolicy does — never silently fall back to the default.
func TestTemplateToTaskSpec_ResourcesDamagedIsAnError(t *testing.T) {
	_, err := templateToTaskSpec(resourcesTemplate(datatypes.JSON(`{"requests":{"cpu":"not-a-quantity"}}`)), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `task "heavy" resources`)
}
