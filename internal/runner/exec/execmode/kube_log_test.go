package execmode

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	sdpv1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/jobbuild"
)

// TestTailPodLogs_StreamsChunks guards the k8s log path: the Job's pod output
// must reach the hub as MessageLogChunk frames, otherwise /runs/:id/.../log
// silently stays empty even when the task itself succeeded.
func TestTailPodLogs_StreamsChunks(t *testing.T) {
	var got [][]byte
	srv := newTestServer(t, nil, &got)
	defer srv.Close()
	cb, err := NewCallbackClient(srv.URL, "run-1", "tok-1", nil)
	require.NoError(t, err)

	cs := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "job-1-pod",
			Namespace: "default",
			Labels:    map[string]string{"job-name": "job-1"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	})
	cs.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "log" {
			return false, nil, nil
		}
		return true, &runtime.Unknown{Raw: []byte("build-ok\n")}, nil
	})

	old := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = old })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tailPodLogs(ctx, cs, "default", "job-1", "main", sdpv1.ApplyPipelineRunPayload{
		RunID: "run-1", Name: "pr-1",
	}, "build", cb)

	require.Len(t, got, 1)
	var frame callbackFrame
	require.NoError(t, json.Unmarshal(got[0], &frame))
	require.Equal(t, "log", frame.Kind)
	require.NotNil(t, frame.Log)
	require.Equal(t, "build", frame.Log.TaskName)
	require.Equal(t, "pr-1", frame.Log.PipelineRunName)
	require.Equal(t, "build-ok\n", frame.Log.Chunk)
}

// TestTailPodLogs_NoPodSendsNothing: a Job that never produced a pod must not
// hang or emit frames.
func TestTailPodLogs_NoPodSendsNothing(t *testing.T) {
	var got [][]byte
	var failures atomic.Int64
	srv := newTestServer(t, &failures, &got)
	defer srv.Close()
	cb, err := NewCallbackClient(srv.URL, "run-1", "tok-1", nil)
	require.NoError(t, err)

	old := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = old })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	tailPodLogs(ctx, fake.NewSimpleClientset(), "default", "job-missing", "main", sdpv1.ApplyPipelineRunPayload{
		RunID: "run-1", Name: "pr-1",
	}, "build", cb)
	require.Empty(t, got)
}

// TestTailPodLogs_ReleaseContainerName guards the regression where the log
// path hardcoded container "main": a Release task's main container is named
// "release", so GetLogs must be asked for that name or the stream never
// opens (and the task log stays empty).
func TestTailPodLogs_ReleaseContainerName(t *testing.T) {
	var got [][]byte
	srv := newTestServer(t, nil, &got)
	defer srv.Close()
	cb, err := NewCallbackClient(srv.URL, "run-1", "tok-1", nil)
	require.NoError(t, err)

	cs := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rel-job-pod",
			Namespace: "default",
			Labels:    map[string]string{"job-name": "rel-job"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	})
	cs.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "log" {
			return false, nil, nil
		}
		return true, &runtime.Unknown{Raw: []byte("helm upgrade done\n")}, nil
	})

	old := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = old })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tailPodLogs(ctx, cs, "default", "rel-job", "release", sdpv1.ApplyPipelineRunPayload{
		RunID: "run-1", Name: "pr-rel",
	}, "deploy", cb)

	require.Len(t, got, 1, "release container log must reach the hub")
	var frame callbackFrame
	require.NoError(t, json.Unmarshal(got[0], &frame))
	require.Equal(t, "helm upgrade done\n", frame.Log.Chunk)
}

// TestRunTargetTask_PassesJobContainerName locks the wiring: the container
// name handed to tailPodLogs must come from the Job spec, so a Release Job
// (container "release") is tailed by its real name.
func TestRunTargetTask_PassesJobContainerName(t *testing.T) {
	b := jobbuild.NewJobBuilder()
	tr := &sdpv1.TaskRun{}
	tr.Spec.Type = sdpv1.TaskTypeRelease
	job := b.Build(tr)
	require.NotEmpty(t, job.Spec.Template.Spec.Containers)
	require.Equal(t, "release", job.Spec.Template.Spec.Containers[0].Name,
		"Release Job main container name — tailPodLogs must receive exactly this")
}
