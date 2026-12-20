package execmode

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	sdpv1alpha1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1alpha1"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/jobbuild"
)

// TestSyntheticTaskRunBuildsTargetJob proves the k8s path uses the shared
// task Job builder without materialising a TaskRun CR: the generated Job has
// the user image and no owner reference to a platform CR.
func TestSyntheticTaskRunBuildsTargetJob(t *testing.T) {
	payload := sdpv1alpha1.ApplyPipelineRunPayload{
		Name: "pr-1", Namespace: "sdp-run", RunID: "run-12345678", RunToken: "tok-1",
		Spec: sdpv1alpha1.PipelineRunSpec{Tasks: []sdpv1alpha1.PipelineTaskSpec{{
			Name: "Build App", Type: sdpv1alpha1.TaskTypeBuild, Image: "golang:1.27",
			Command: []string{"go"}, Args: []string{"build", "./..."},
		}}},
	}
	task := payload.Spec.Tasks[0]

	tr := syntheticTaskRun(payload, payload.Namespace, task)
	require.Equal(t, "Build App", tr.Spec.TaskName)
	require.Equal(t, "golang:1.27", tr.Spec.Image)
	require.Equal(t, payload.RunID, tr.Spec.HubRunID)
	require.Equal(t, payload.RunToken, tr.Spec.HubRunToken)

	job := jobbuild.NewJobBuilder().Build(tr)
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	require.Equal(t, "golang:1.27", job.Spec.Template.Spec.Containers[0].Image)
	require.Empty(t, job.OwnerReferences, "target task Job must not own/be owned by a platform CR")
	require.Equal(t, payload.Name, job.Labels["sdp.io/pipeline-run"])
	require.Equal(t, "taskrun-"+taskJobName(payload, task), job.Name)
}

func TestSanitizeNameIsKubernetesSafe(t *testing.T) {
	require.Equal(t, "build-app", sanitizeName("Build / App"))
	require.Equal(t, "task", sanitizeName("!!!"))
}

// A Forbidden from the target API server names the credential's identity,
// the namespace and the missing verb, and keeps the server text so the
// target cluster's administrator can act on it. The raw server message
// alone reads like a hub defect; the exec Job acts as the user-supplied
// kubeconfig's identity, so the fix belongs to the credential.
func TestDescribeForbiddenNamesCredentialAndNamespace(t *testing.T) {
	forbidden := apierrors.NewForbidden(
		corev1.Resource("configmaps"), "sdp-hub-ca",
		fmt.Errorf(`User "system:serviceaccount:sdp-workflow:hub" cannot get resource "configmaps" in API group "" in the namespace "sdp-run"`))
	err := describeForbidden(forbidden, "sdp-run", "configmaps", "get/create")
	msg := err.Error()
	for _, want := range []string{"credential identity", "get/create", "configmaps", `"sdp-run"`, "not hub"} {
		if !strings.Contains(msg, want) {
			t.Errorf("describeForbidden() = %q, want it to contain %q", msg, want)
		}
	}
	if !strings.Contains(msg, `cannot get resource "configmaps"`) {
		t.Errorf("describeForbidden() must keep the server text for the administrator, got %q", msg)
	}
	if !errors.Is(err, forbidden) {
		t.Errorf("describeForbidden() must wrap the original so callers can still inspect it")
	}
}

func TestDescribeForbiddenPassesOtherErrorsThrough(t *testing.T) {
	other := apierrors.NewNotFound(corev1.Resource("configmaps"), "sdp-hub-ca")
	if got := describeForbidden(other, "sdp-run", "configmaps", "get"); got != other {
		t.Errorf("non-Forbidden error must pass through unchanged, got %v", got)
	}
	plain := fmt.Errorf("connection refused")
	if got := describeForbidden(plain, "sdp-run", "configmaps", "get"); got != plain {
		t.Errorf("plain error must pass through unchanged, got %v", got)
	}
}

// forbiddenOn returns a fake clientset whose <verb> on <resource> is
// denied by the API server, letting ensureHubCAConfigMap be exercised on
// the exact failure a mis-scoped credential produces.
func forbiddenOn(verb, resource string) *fake.Clientset {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor(verb, resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(
			corev1.Resource(resource), "sdp-hub-ca", errors.New("denied by test"))
	})
	return cs
}

// Get Forbidden: the identity cannot even look up the CA ConfigMap. The
// message must name get, not create — an administrator who reads
// "lacks create" would check the wrong verb.
func TestEnsureHubCAConfigMap_GetForbiddenNamesGet(t *testing.T) {
	err := ensureHubCAConfigMap(context.Background(), forbiddenOn("get", "configmaps"), "sdp-run", "ca")
	require.Error(t, err)
	require.Contains(t, err.Error(), `lacks get on configmaps in namespace "sdp-run"`)
	require.NotContains(t, err.Error(), "create")
}

// Get NotFound, Create Forbidden: the first run on a namespace where the
// identity may read but not write. Must name create alone.
func TestEnsureHubCAConfigMap_CreateForbiddenNamesCreate(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("configmaps"), "sdp-hub-ca", errors.New("denied by test"))
	})
	err := ensureHubCAConfigMap(context.Background(), cs, "sdp-run", "ca")
	require.Error(t, err)
	require.Contains(t, err.Error(), `lacks create on configmaps in namespace "sdp-run"`)
	require.NotContains(t, err.Error(), "lacks get")
}

// Happy path against the default fake tracker: create on first call,
// update on the second, no error either time.
func TestEnsureHubCAConfigMap_CreateThenUpdate(t *testing.T) {
	cs := fake.NewSimpleClientset()
	require.NoError(t, ensureHubCAConfigMap(context.Background(), cs, "sdp-run", "ca-1"))
	require.NoError(t, ensureHubCAConfigMap(context.Background(), cs, "sdp-run", "ca-2"))
	cm, err := cs.CoreV1().ConfigMaps("sdp-run").Get(context.Background(), jobbuild.HubCAConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "ca-2", cm.Data[jobbuild.HubCAKey])
}
