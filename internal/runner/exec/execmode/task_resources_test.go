package execmode

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sdpv1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// TestNewTargetJobBuilder_DefaultTaskResourcesFromEnv pins the hub#106 wiring:
// the four SDP_TASK_* env values the chart renders into the exec container
// become the platform-default resources for every target-side task Job. Before
// this wiring the JobBuilder field existed but nothing assigned it, so task
// Jobs ran with no resources at all.
func TestNewTargetJobBuilder_DefaultTaskResourcesFromEnv(t *testing.T) {
	t.Setenv("SDP_TASK_CPU_REQUEST", "500m")
	t.Setenv("SDP_TASK_MEMORY_REQUEST", "512Mi")
	t.Setenv("SDP_TASK_CPU_LIMIT", "2")
	t.Setenv("SDP_TASK_MEMORY_LIMIT", "2Gi")

	def := newTargetJobBuilder(nil).DefaultTaskResources
	require.NotNil(t, def)
	require.Equal(t, "500m", def.Requests.Cpu().String())
	require.Equal(t, "512Mi", def.Requests.Memory().String())
	require.Equal(t, "2", def.Limits.Cpu().String())
	require.Equal(t, "2Gi", def.Limits.Memory().String())
}

// All four env unset: no default is applied, so a task Job keeps whatever its
// spec declares (possibly nothing) — the pre-hub#106 shape.
func TestNewTargetJobBuilder_NoDefaultWhenEnvUnset(t *testing.T) {
	for _, k := range []string{"SDP_TASK_CPU_REQUEST", "SDP_TASK_MEMORY_REQUEST", "SDP_TASK_CPU_LIMIT", "SDP_TASK_MEMORY_LIMIT"} {
		t.Setenv(k, "")
	}
	require.Nil(t, newTargetJobBuilder(nil).DefaultTaskResources)
}

// A bad quantity anywhere in the request pair disables the whole default
// (ParseDefaultTaskResources degrades to "no default" as a unit, not per
// slot), so a half-valid env can never produce a lopsided Job.
func TestNewTargetJobBuilder_BadQuantityDisablesDefault(t *testing.T) {
	t.Setenv("SDP_TASK_CPU_REQUEST", "not-a-quantity")
	t.Setenv("SDP_TASK_MEMORY_REQUEST", "256Mi")
	t.Setenv("SDP_TASK_CPU_LIMIT", "2")
	t.Setenv("SDP_TASK_MEMORY_LIMIT", "2Gi")
	require.Nil(t, newTargetJobBuilder(nil).DefaultTaskResources)
}

// End to end through the builder: a task with no resources gets the chart
// defaults on its main container; a task that declares resources keeps them.
func TestNewTargetJobBuilder_BuildAppliesDefaultsToTaskJob(t *testing.T) {
	t.Setenv("SDP_TASK_CPU_REQUEST", "500m")
	t.Setenv("SDP_TASK_MEMORY_REQUEST", "512Mi")
	t.Setenv("SDP_TASK_CPU_LIMIT", "2")
	t.Setenv("SDP_TASK_MEMORY_LIMIT", "2Gi")

	payload := sdpv1.ApplyPipelineRunPayload{
		Name: "pr-res", Namespace: "default", RunID: "run-res-0001", RunToken: "tok",
		Spec: sdpv1.PipelineRunSpec{Tasks: []sdpv1.PipelineTaskSpec{{
			Name: "Build App", Type: sdpv1.TaskTypeBuild, Image: "golang:1.27",
			Command: []string{"go"}, Args: []string{"build", "./..."},
		}, {
			Name: "Heavy", Type: sdpv1.TaskTypeTest, Image: "golang:1.27",
			Command: []string{"go"}, Args: []string{"test", "./..."},
		}}},
	}
	tasks := payload.Spec.Tasks
	// The second task declares its own footprint on the protocol spec; it
	// must survive syntheticTaskRun and win over the default (hub#106 S3).
	tasks[1].Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m")},
	}

	b := newTargetJobBuilder(nil)
	plain := b.Build(syntheticTaskRun(payload, "default", tasks[0])).Spec.Template.Spec.Containers[0].Resources
	require.Equal(t, "500m", plain.Requests.Cpu().String())
	require.Equal(t, "512Mi", plain.Requests.Memory().String())
	require.Equal(t, "2Gi", plain.Limits.Memory().String())

	heavy := b.Build(syntheticTaskRun(payload, "default", tasks[1])).Spec.Template.Spec.Containers[0].Resources
	require.Equal(t, "1500m", heavy.Requests.Cpu().String(), "spec-provided requests must win over defaults")
	_, hasMem := heavy.Requests[corev1.ResourceMemory]
	require.False(t, hasMem, "a present Requests map is kept verbatim; no per-key mixing")
	require.Equal(t, "2Gi", heavy.Limits.Memory().String(), "an absent Limits map is still filled from the default")
}
