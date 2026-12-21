package execmode

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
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
		Name: "pr-1", Namespace: "default", RunID: "run-12345678", RunToken: "tok-1",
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
		fmt.Errorf(`User "system:serviceaccount:sdp-workflow:hub" cannot get resource "configmaps" in API group "" in the namespace "default"`))
	err := describeForbidden(forbidden, "default", "configmaps", "get/create")
	msg := err.Error()
	for _, want := range []string{"credential identity", "get/create", "configmaps", `"default"`, "not hub"} {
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
	if got := describeForbidden(other, "default", "configmaps", "get"); got != other {
		t.Errorf("non-Forbidden error must pass through unchanged, got %v", got)
	}
	plain := fmt.Errorf("connection refused")
	if got := describeForbidden(plain, "default", "configmaps", "get"); got != plain {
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
	err := ensureHubCAConfigMap(context.Background(), forbiddenOn("get", "configmaps"), "default", "ca")
	require.Error(t, err)
	require.Contains(t, err.Error(), `lacks get on configmaps in namespace "default"`)
	require.NotContains(t, err.Error(), "create")
}

// Get NotFound, Create Forbidden: the first run on a namespace where the
// identity may read but not write. Must name create alone.
func TestEnsureHubCAConfigMap_CreateForbiddenNamesCreate(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("configmaps"), "sdp-hub-ca", errors.New("denied by test"))
	})
	err := ensureHubCAConfigMap(context.Background(), cs, "default", "ca")
	require.Error(t, err)
	require.Contains(t, err.Error(), `lacks create on configmaps in namespace "default"`)
	require.NotContains(t, err.Error(), "lacks get")
}

// Happy path against the default fake tracker: create on first call,
// update on the second, no error either time.
func TestEnsureHubCAConfigMap_CreateThenUpdate(t *testing.T) {
	cs := fake.NewSimpleClientset()
	require.NoError(t, ensureHubCAConfigMap(context.Background(), cs, "default", "ca-1"))
	require.NoError(t, ensureHubCAConfigMap(context.Background(), cs, "default", "ca-2"))
	cm, err := cs.CoreV1().ConfigMaps("default").Get(context.Background(), jobbuild.HubCAConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "ca-2", cm.Data[jobbuild.HubCAKey])
}

// A missing segment namespace is the normal first-run state of a target
// cluster; the exec path creates it instead of failing the run.
func TestEnsureNamespace_CreatesWhenMissing(t *testing.T) {
	cs := fake.NewSimpleClientset()
	require.NoError(t, ensureNamespace(context.Background(), cs, "default"))
	ns, err := cs.CoreV1().Namespaces().Get(context.Background(), "default", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "default", ns.Name)
	// Second call is a no-op and must not error on the existing object.
	require.NoError(t, ensureNamespace(context.Background(), cs, "default"))
}

func TestEnsureNamespace_CreateForbiddenNamesPermission(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("namespaces"), "default", errors.New("denied by test"))
	})
	err := ensureNamespace(context.Background(), cs, "default")
	require.Error(t, err)
	require.Contains(t, err.Error(), `lacks create on namespaces`)
	require.NotContains(t, err.Error(), "cannot reach")
}

// Without the task ServiceAccount the Job controller cannot create the task
// pod and the Job stays 0/1 forever; the exec path creates the SA so the
// pod can be scheduled.
func TestEnsureTaskServiceAccount_CreatesWhenMissing(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	require.NoError(t, ensureTaskServiceAccount(context.Background(), cs, "default", "sdp-deploy"))
	sa, err := cs.CoreV1().ServiceAccounts("default").Get(context.Background(), "sdp-deploy", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "sdp-deploy", sa.Name)
	// Idempotent on an existing SA.
	require.NoError(t, ensureTaskServiceAccount(context.Background(), cs, "default", "sdp-deploy"))
}

func TestEnsureTaskServiceAccount_CreateForbiddenNamesPermission(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	cs.PrependReactor("create", "serviceaccounts", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("serviceaccounts"), "sdp-deploy", errors.New("denied by test"))
	})
	err := ensureTaskServiceAccount(context.Background(), cs, "default", "sdp-deploy")
	require.Error(t, err)
	require.Contains(t, err.Error(), `lacks create on serviceaccounts in namespace "default"`)
	require.NotContains(t, err.Error(), "cannot reach")
}

// A kubeconfig server line may embed basic-auth credentials. The run
// message is persisted and rendered in the console, so the password must
// not travel with it.
func TestRedactHostStripsUserInfo(t *testing.T) {
	cases := map[string]string{
		"https://user:secret@10.0.0.5:6443": "https://user:xxxxx@10.0.0.5:6443",
		"https://10.0.0.5:6443":             "https://10.0.0.5:6443",
		"https://kubernetes.default.svc":    "https://kubernetes.default.svc",
		"://not a url":                      "://not a url",
	}
	for in, want := range cases {
		if got := redactHost(in); got != want {
			t.Errorf("redactHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// The first call to the target API server decides between two messages:
// a permission problem keeps describeForbidden's guidance; anything else
// is a reachability failure and must say so, naming the (redacted)
// server and the namespace.
func TestDescribeTargetFailure(t *testing.T) {
	forbidden := apierrors.NewForbidden(corev1.Resource("configmaps"), "sdp-hub-ca", errors.New("denied"))
	msg := describeTargetFailure(forbidden, "https://10.0.0.5:6443", "default").Error()
	if !strings.Contains(msg, "credential identity lacks") {
		t.Errorf("Forbidden must keep permission guidance, got %q", msg)
	}
	if strings.Contains(msg, "cannot reach") {
		t.Errorf("Forbidden must not be reported as unreachable, got %q", msg)
	}

	refused := errors.New("dial tcp 10.0.0.5:6443: connection refused")
	msg = describeTargetFailure(refused, "https://user:secret@10.0.0.5:6443", "default").Error()
	for _, want := range []string{"cannot reach target environment", `user:xxxxx@10.0.0.5:6443`, `"default"`, "connection refused"} {
		if !strings.Contains(msg, want) {
			t.Errorf("reachability failure must contain %q, got %q", want, msg)
		}
	}
	if strings.Contains(msg, "secret") {
		t.Errorf("password leaked into run message: %q", msg)
	}
	if !errors.Is(describeTargetFailure(refused, "h", "n"), refused) {
		t.Errorf("original error must stay wrapped")
	}
}

// A Release task runs helm as the task ServiceAccount in its target
// namespace; when that identity lacks a helm-needed permission the launch
// must fail before any task Job exists, naming the exact grant.
func TestPreflightReleaseRBACDeniedFailsBeforeLaunch(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		r := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		allowed := r.Spec.ResourceAttributes.Resource != "secrets"
		return true, &authorizationv1.SubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed},
		}, nil
	})
	tasks := []sdpv1alpha1.PipelineTaskSpec{{
		Name: "release", Type: sdpv1alpha1.TaskTypeRelease,
		ReleaseSpec: &sdpv1alpha1.ReleaseSpec{TargetNamespace: "shop"},
	}}
	err := preflightReleaseRBAC(context.Background(), cs, tasks, "sdp-deploy", "default")
	require.Error(t, err)
	for _, want := range []string{"system:serviceaccount:default:sdp-deploy", "create", "secrets", `namespace "shop"`, "administrator"} {
		require.Contains(t, err.Error(), want)
	}
}

// The review is issued by the kubeconfig identity; an identity that may not
// create reviews at all must not block the launch — the preflight is a
// diagnosis, not an authorization gate of its own.
func TestPreflightReleaseRBACSkipsWhenReviewForbidden(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(
			authorizationv1.Resource("subjectaccessreviews"), "", errors.New("denied by test"))
	})
	tasks := []sdpv1alpha1.PipelineTaskSpec{{
		Name: "release", Type: sdpv1alpha1.TaskTypeRelease,
		ReleaseSpec: &sdpv1alpha1.ReleaseSpec{TargetNamespace: "shop"},
	}}
	require.NoError(t, preflightReleaseRBAC(context.Background(), cs, tasks, "sdp-deploy", "default"))
}

// Only Release tasks act in a target namespace; a Build-only segment issues
// no review at all.
func TestPreflightReleaseRBACNoReleaseNoReview(t *testing.T) {
	cs := fake.NewSimpleClientset()
	calls := 0
	cs.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		return true, &authorizationv1.SubjectAccessReview{}, nil
	})
	tasks := []sdpv1alpha1.PipelineTaskSpec{{
		Name: "build", Type: sdpv1alpha1.TaskTypeBuild, Image: "golang:1.27",
	}}
	require.NoError(t, preflightReleaseRBAC(context.Background(), cs, tasks, "sdp-deploy", "default"))
	require.Equal(t, 0, calls)
}
