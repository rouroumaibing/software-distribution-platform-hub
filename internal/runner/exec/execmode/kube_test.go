package execmode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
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

// The task Job mounts the kubeconfig Secret by a name derived from the Job
// name; the exec path writes the Secret right after the Job exists, with the
// Job as controller owner so it is collected together with the Job.
func TestEnsureKubeconfigSecret_CreatesVerbatimWithJobOwner(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "sdp-task-x", Namespace: "default", UID: "uid-1"}}
	kc := []byte("apiVersion: v1\nclusters: []\n")
	require.NoError(t, ensureKubeconfigSecret(context.Background(), cs, "default", jobbuild.KubeconfigSecretName(job.Name), kc, job))
	secret, err := cs.CoreV1().Secrets("default").Get(context.Background(), "sdp-kubeconfig-sdp-task-x", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, kc, secret.Data["kubeconfig"], "kubeconfig bytes must pass through verbatim")
	require.Len(t, secret.OwnerReferences, 1)
	require.Equal(t, "Job", secret.OwnerReferences[0].Kind)
	require.Equal(t, "sdp-task-x", secret.OwnerReferences[0].Name)
	require.NotNil(t, secret.OwnerReferences[0].Controller)
	require.True(t, *secret.OwnerReferences[0].Controller)
}

// A rerun reuses the Job name; a Secret left from the previous segment must
// be replaced rather than fail with AlreadyExists.
func TestEnsureKubeconfigSecret_ReplacesStale(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "sdp-task-x", Namespace: "default", UID: "uid-2"}}
	name := jobbuild.KubeconfigSecretName(job.Name)
	stale := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: map[string][]byte{"kubeconfig": []byte("old")}}
	_, err := cs.CoreV1().Secrets("default").Create(context.Background(), stale, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, ensureKubeconfigSecret(context.Background(), cs, "default", name, []byte("new"), job))
	secret, err := cs.CoreV1().Secrets("default").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []byte("new"), secret.Data["kubeconfig"])
}

func TestEnsureKubeconfigSecret_CreateForbiddenNamesPermission(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	cs.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "sdp-kubeconfig-x", errors.New("denied by test"))
	})
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default", UID: "uid-3"}}
	err := ensureKubeconfigSecret(context.Background(), cs, "default", jobbuild.KubeconfigSecretName("x"), []byte("kc"), job)
	require.Error(t, err)
	require.Contains(t, err.Error(), `lacks create on secrets in namespace "default"`)
	require.NotContains(t, err.Error(), "cannot reach")
}

func TestEnsureKubeconfigSecret_RejectsEmptyMaterial(t *testing.T) {
	cs := fake.NewSimpleClientset()
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default", UID: "uid-4"}}
	err := ensureKubeconfigSecret(context.Background(), cs, "default", jobbuild.KubeconfigSecretName("x"), nil, job)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no kubeconfig material")
}

// A task Job must be deleted with background propagation so its pods and the
// kubeconfig Secret that names it as owner are collected with it. An empty
// DeleteOptions keeps the pods and strips the owner reference from dependent
// objects, leaving orphaned pods and credentials in the target namespace.
func TestTaskJobDeleteOptions_UseBackgroundPropagation(t *testing.T) {
	opts := taskJobDeleteOptions()
	require.NotNil(t, opts.PropagationPolicy)
	require.Equal(t, metav1.DeletePropagationBackground, *opts.PropagationPolicy)

	cs := fake.NewSimpleClientset()
	_, err := cs.BatchV1().Jobs("default").Create(context.Background(),
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "sdp-task-x", Namespace: "default"}},
		metav1.CreateOptions{})
	require.NoError(t, err)

	var seen []metav1.DeleteOptions
	cs.PrependReactor("delete", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		seen = append(seen, a.(k8stesting.DeleteAction).GetDeleteOptions())
		return false, nil, nil
	})

	require.NoError(t, cs.BatchV1().Jobs("default").Delete(context.Background(), "sdp-task-x", taskJobDeleteOptions()))
	require.Len(t, seen, 1)
	require.NotNil(t, seen[0].PropagationPolicy)
	require.Equal(t, metav1.DeletePropagationBackground, *seen[0].PropagationPolicy)
}

// Only a Release task mounts the kubeconfig Secret, so only a Release task may
// have the credential written into the target namespace. A Build task must run
// without leaving a kubeconfig Secret behind. runTargetTask polls until the Job
// finishes, so the Job is made Succeeded through a reactor and the call is
// bounded by a context that is cancelled once the Create has been observed.
func TestRunTargetTask_OnlyReleaseWritesKubeconfigSecret(t *testing.T) {
	payload := sdpv1alpha1.ApplyPipelineRunPayload{
		Name: "pr-1", Namespace: "default", RunID: "run-abcdef12", RunToken: "tok-1",
		Spec: sdpv1alpha1.PipelineRunSpec{Tasks: []sdpv1alpha1.PipelineTaskSpec{{
			Name: "build", Type: sdpv1alpha1.TaskTypeBuild, Image: "golang:1.27",
			Command: []string{"true"},
			// Bounds the poll loop: the Job answers Succeeded on the first
			// poll, and a short deadline keeps the test off wall-clock time.
			TimeoutSeconds: 1,
		}}},
	}
	for _, tc := range []struct {
		typ      sdpv1alpha1.PipelineTaskType
		wantSecs int
	}{
		{sdpv1alpha1.TaskTypeBuild, 0},
		{sdpv1alpha1.TaskTypeRelease, 1},
	} {
		t.Run(string(tc.typ), func(t *testing.T) {
			task := payload.Spec.Tasks[0]
			task.Type = tc.typ
			if tc.typ == sdpv1alpha1.TaskTypeRelease {
				task.ReleaseSpec = &sdpv1alpha1.ReleaseSpec{
					Source:   sdpv1alpha1.ReleaseSourceManifest,
					Manifest: &sdpv1alpha1.ManifestSource{Content: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"},
				}
			}

			cs := fake.NewSimpleClientset()
			secretCreates := 0
			cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
				secretCreates++
				return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "x", errors.New("stop after observe"))
			})
			// The Job answers Succeeded on the first poll so runTargetTask
			// returns without waiting on wall-clock time.
			jobGets := 0
			cs.PrependReactor("get", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
				jobGets++
				return true, &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{Name: taskJobName(payload, task), Namespace: "default"},
					Status:     batchv1.JobStatus{Succeeded: 1},
				}, nil
			})
			// Shorten the poll so the first Get lands well inside the deadline;
			// without this the loop would hit the task timeout before polling.
			prevPoll := pollInterval
			pollInterval = 10 * time.Millisecond
			t.Cleanup(func() { pollInterval = prevPoll })

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// A real HTTP endpoint matters: a refused connection makes the
			// callback client burn through its bounded retry on every frame.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			cb, err := NewCallbackClient(srv.URL, "run-abcdef12", "tok-1", nil)
			require.NoError(t, err)
			summary := newTaskSummary(payload.Spec.Tasks)

			done := make(chan struct{})
			go func() {
				defer close(done)
				runTargetTask(ctx, cs, jobbuild.NewJobBuilder(), payload, []byte("kubeconfig-bytes"), "default", task, summary, cb)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("runTargetTask did not return")
			}

			require.Equal(t, tc.wantSecs, secretCreates, "kubeconfig Secret writes for task type %s", tc.typ)
			switch tc.typ {
			case sdpv1alpha1.TaskTypeBuild:
				// No Secret is needed, so the Job runs to its Succeeded verdict.
				require.Positive(t, jobGets, "the Job must be polled for its verdict")
				require.Equal(t, sdpv1alpha1.TaskRunSucceeded, summary.state[task.Name])
			case sdpv1alpha1.TaskTypeRelease:
				// The reactor refuses the Secret write on purpose: a Release
				// task cannot proceed without the kubeconfig and must fail.
				require.Equal(t, sdpv1alpha1.TaskRunFailed, summary.state[task.Name])
				require.Contains(t, summary.message[task.Name], "create kubeconfig secret")
			}
		})
	}
}
