package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"

	pipelinemodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// typeConfiguredTemplate is a task template row whose type-specific columns are
// all populated. It models a row whose type was edited after the configs were
// written: Update keeps the previous type's config on the row, so a non-Approval
// row can still carry approvalConfig, and so on.
func typeConfiguredTemplate(taskType runnerapi.PipelineTaskType) *pipelinemodels.PipelineTaskTemplate {
	return &pipelinemodels.PipelineTaskTemplate{
		Name:           "verify",
		Type:           taskType,
		Image:          "golang:1.27",
		ScriptPath:     "build.sh",
		TimeoutSeconds: 300,
		Privileged:     true,
		ScriptArgs:     datatypes.JSON(`["--verbose"]`),
		Command:        datatypes.JSON(`["make"]`),
		Args:           datatypes.JSON(`["test"]`),
		Produces:       datatypes.JSON(`["report.xml"]`),
		Consumes:       datatypes.JSON(`["binary"]`),
		RetryPolicy:    datatypes.JSON(`{"maxRetries":2,"backoff":"30s"}`),
		ApprovalConfig: datatypes.JSON(`{"requiredApprovals":1,"allowedApprovers":["alice"]}`),
		RolloutConfig:  datatypes.JSON(`{"workloadRef":"demo","stableImage":"app:1","canaryImage":"app:2","steps":[{"weight":50}]}`),
		ReleaseConfig:  datatypes.JSON(`{"source":"chart","chart":{"name":"demo","version":"1.0.0"}}`),
	}
}

func convertForType(t *testing.T, taskType runnerapi.PipelineTaskType) *runnerapi.PipelineTaskSpec {
	t.Helper()
	spec, err := templateToTaskSpec(typeConfiguredTemplate(taskType), nil)
	require.NoError(t, err)
	return spec
}

// A Test task is converted exactly like a Build task: templateToTaskSpec has no
// Test branch, so every field but Type must come out identical.
func TestTemplateToTaskSpec_TestIsBuiltLikeBuild(t *testing.T) {
	test := convertForType(t, runnerapi.TaskTypeTest)
	build := convertForType(t, runnerapi.TaskTypeBuild)

	assert.Equal(t, runnerapi.TaskTypeTest, test.Type)
	assert.Equal(t, runnerapi.TaskTypeBuild, build.Type)

	// Same input row apart from Type => same spec apart from Type.
	test.Type, build.Type = "", ""
	assert.Equal(t, build, test)

	// The common fields really were translated, not merely equal because both
	// sides are empty.
	assert.Equal(t, []string{"make"}, test.Command)
	assert.Equal(t, []string{"test"}, test.Args)
	assert.Equal(t, []string{"report.xml"}, test.Produces)
	assert.Equal(t, []string{"binary"}, test.Consumes)
	require.NotNil(t, test.RetryPolicy)
	assert.Equal(t, int32(2), test.RetryPolicy.MaxRetries)
	assert.Equal(t, "golang:1.27", test.Image)
	assert.True(t, test.Privileged)
}

// Type-specific configs are gated on Type, not on presence. A Test row that
// still carries approval / rollout / release configs (left over from an earlier
// type, or simply never cleared) must not have them translated into the spec.
func TestTemplateToTaskSpec_TestIgnoresForeignTypeConfigs(t *testing.T) {
	spec := convertForType(t, runnerapi.TaskTypeTest)

	assert.Nil(t, spec.ApprovalConfig)
	assert.Nil(t, spec.RolloutSpec)
	assert.Nil(t, spec.ReleaseSpec)
}

// Control for the test above: the very same row converted as Approval / Release
// does translate its config. This proves the nil assertions are a property of
// the Type gate and not of the fixture (a fixture whose configs never decode
// would make the previous test pass vacuously).
func TestTemplateToTaskSpec_ForeignConfigFixtureDecodesForItsOwnType(t *testing.T) {
	approval := convertForType(t, runnerapi.TaskTypeApproval)
	require.NotNil(t, approval.ApprovalConfig)
	assert.Nil(t, approval.RolloutSpec)
	assert.Nil(t, approval.ReleaseSpec)

	release := convertForType(t, runnerapi.TaskTypeRelease)
	require.NotNil(t, release.RolloutSpec)
	require.NotNil(t, release.ReleaseSpec)
	assert.Nil(t, release.ApprovalConfig)
}

// A Test task takes no part in the approval gate: HasApprovalGate looks at Type,
// so a Test row carrying approvalConfig must not turn the run into a gated one.
func TestHasApprovalGate_IgnoresTestTaskWithApprovalConfig(t *testing.T) {
	spec := convertForType(t, runnerapi.TaskTypeTest)
	assert.False(t, HasApprovalGate([]runnerapi.PipelineTaskSpec{*spec}))
}

// The spec JSON keeps a Test task distinguishable from Build end to end, so the
// runner and the audit trail see the user's intent rather than a derived value.
func TestTemplateToTaskSpec_TypeSurvivesWireRoundTrip(t *testing.T) {
	spec := convertForType(t, runnerapi.TaskTypeTest)
	raw, err := json.Marshal(spec)
	require.NoError(t, err)

	var back runnerapi.PipelineTaskSpec
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, runnerapi.TaskTypeTest, back.Type)
}
