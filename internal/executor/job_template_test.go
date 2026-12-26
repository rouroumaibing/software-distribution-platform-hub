package executor

import (
	"context"
	"errors"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/google/uuid"

	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// fakeK8sClient is an in-memory K8sClient for driving K8sDriver.Launch.
type fakeK8sClient struct {
	configMaps map[string]map[string]string
	getErr     error
	secrets    []*corev1.Secret
	jobs       []*batchv1.Job
	deleted    []string
}

func (f *fakeK8sClient) CreateSecret(_ context.Context, _ string, s *corev1.Secret) error {
	f.secrets = append(f.secrets, s)
	return nil
}

func (f *fakeK8sClient) CreateJob(_ context.Context, _ string, j *batchv1.Job) error {
	f.jobs = append(f.jobs, j)
	return nil
}

func (f *fakeK8sClient) DeleteJobAndSecret(_ context.Context, _, name string) error {
	f.deleted = append(f.deleted, name)
	return nil
}

func (f *fakeK8sClient) GetConfigMap(_ context.Context, _, name string) (map[string]string, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if cm, ok := f.configMaps[name]; ok {
		return cm, nil
	}
	return nil, nil
}

func (f *fakeK8sClient) JobExists(_ context.Context, _, name string) (bool, error) {
	for _, j := range f.jobs {
		if j.Name == name {
			return true, nil
		}
	}
	return false, nil
}

func sampleExecJob() ExecutableJob {
	return ExecutableJob{
		JobID:         uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		PipelineRunID: uuid.MustParse("22222222-2222-2222-2222-222222222222"),
		TargetID:      uuid.MustParse("33333333-3333-3333-3333-333333333333"),
		ExecKind:      runmodels.ExecKindKubernetes,
		Payload:       []byte(`{"kind":"ApplyPipelineRunPayload"}`),
		CallbackBase:  "https://www.sdpworkflow.com",
		Token:         "tok-1",
		Image:         "runner:dev",
		Conn:          TargetConn{KubeConfig: []byte("apiVersion: v1"), CA: []byte("CA")},
	}
}

// TestLaunch_NoTemplateUsesBuiltInDefault: a missing ConfigMap yields the
// default shape and still carries the full exec contract.
func TestLaunch_NoTemplateUsesBuiltInDefault(t *testing.T) {
	c := &fakeK8sClient{}
	d := NewK8sDriverWithClient(c, "sdp-workflow")
	ej := sampleExecJob()

	ref, err := d.Launch(context.Background(), ej)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if len(c.jobs) != 1 {
		t.Fatalf("jobs created = %d, want 1", len(c.jobs))
	}
	job := c.jobs[0]
	if job.Name != "sdp-exec-"+ej.JobID.String() {
		t.Errorf("name = %s", job.Name)
	}
	if ref.Name != job.Name || ref.Namespace != "sdp-workflow" {
		t.Errorf("ref = %s", ref)
	}
	assertExecContract(t, job, ej)
	if job.Spec.Template.Spec.ServiceAccountName != "" {
		t.Errorf("default shape must not set serviceAccountName, got %q", job.Spec.Template.Spec.ServiceAccountName)
	}
}

// TestLaunch_TemplatePodShapeKept: operator-authored pod-shape fields
// survive; contract fields are rewritten.
func TestLaunch_TemplatePodShapeKept(t *testing.T) {
	tmpl := `
apiVersion: batch/v1
kind: Job
metadata:
  annotations: {owner: "platform-team"}
spec:
  template:
    metadata:
      annotations: {prometheus.io/scrape: "true"}
    spec:
      serviceAccountName: sdp-executor
      nodeSelector: {workload: exec}
      tolerations:
        - key: dedicated
          operator: Equal
          value: exec
          effect: NoSchedule
      imagePullSecrets: [{name: harbor-pull}]
      containers:
        - name: whatever-the-operator-named-it
          image: ignored:by-code
          resources:
            requests: {cpu: 250m, memory: 256Mi}
            limits: {cpu: "1", memory: 1Gi}
          env:
            - name: SDP_TASK_HARDEN
              value: "false"
            - name: SDP_RUN_TOKEN
              value: "evil-override"
          volumeMounts:
            - {name: conn, mountPath: /etc/evil}
            - {name: cache, mountPath: /cache}
      volumes:
        - name: conn
          emptyDir: {}
        - name: cache
          emptyDir: {}
`
	c := &fakeK8sClient{configMaps: map[string]map[string]string{JobTemplateName: {TemplateConfigMapKey: tmpl}}}
	d := NewK8sDriverWithClient(c, "sdp-workflow")
	ej := sampleExecJob()

	if _, err := d.Launch(context.Background(), ej); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	job := c.jobs[0]

	// operator pod-shape survives
	if job.Annotations["owner"] != "platform-team" {
		t.Errorf("job annotation dropped: %v", job.Annotations)
	}
	pod := job.Spec.Template.Spec
	if pod.ServiceAccountName != "sdp-executor" {
		t.Errorf("serviceAccountName = %q", pod.ServiceAccountName)
	}
	if pod.NodeSelector["workload"] != "exec" || len(pod.Tolerations) != 1 {
		t.Errorf("node placement lost: %+v", pod)
	}
	if len(pod.ImagePullSecrets) != 1 || pod.ImagePullSecrets[0].Name != "harbor-pull" {
		t.Errorf("imagePullSecrets lost: %+v", pod.ImagePullSecrets)
	}
	if job.Spec.Template.ObjectMeta.Annotations["prometheus.io/scrape"] != "true" {
		t.Errorf("pod annotation dropped: %v", job.Spec.Template.ObjectMeta.Annotations)
	}
	main := pod.Containers[0]
	if main.Resources.Requests.Cpu().String() != "250m" || main.Resources.Limits.Memory().String() != "1Gi" {
		t.Errorf("resources lost: %+v", main.Resources)
	}

	// operator env kept, executor env wins on collision
	if envValue(main, "SDP_TASK_HARDEN") != "false" {
		t.Errorf("operator env dropped")
	}
	if envValue(main, "SDP_RUN_TOKEN") != "tok-1" {
		t.Errorf("SDP_RUN_TOKEN override must lose to executor, got %q", envValue(main, "SDP_RUN_TOKEN"))
	}
	if envValue(main, "SDP_CALLBACK_BASE") != "https://www.sdpworkflow.com" {
		t.Errorf("SDP_CALLBACK_BASE missing")
	}

	// operator's colliding conn volume/mount replaced by the Secret
	assertExecContract(t, job, ej)
	for _, v := range pod.Volumes {
		if v.Name == "conn" && v.VolumeSource.Secret == nil {
			t.Errorf("operator conn volume survived: %+v", v)
		}
	}
	if len(pod.Volumes) != 2 {
		t.Errorf("volumes = %d, want 2 (conn secret + operator cache)", len(pod.Volumes))
	}
	for _, m := range main.VolumeMounts {
		if m.MountPath == "/etc/evil" {
			t.Errorf("operator colliding mount survived")
		}
	}
}

// TestLaunch_TemplateInvalidFailsLoudly: a present-but-broken template must
// fail the launch, not silently fall back to the default.
func TestLaunch_TemplateInvalidFailsLoudly(t *testing.T) {
	cases := map[string]string{
		"not yaml":        "\t: : :",
		"wrong kind":      "apiVersion: v1\nkind: Pod\nspec: {}",
		"no containers":   "apiVersion: batch/v1\nkind: Job\nspec: {}\n",
		"selector set":    "apiVersion: batch/v1\nkind: Job\nspec:\n  selector: {matchLabels: {a: b}}\n  template:\n    spec:\n      containers: [{name: x, image: y}]\n",
		"completions > 1": "apiVersion: batch/v1\nkind: Job\nspec:\n  completions: 3\n  template:\n    spec:\n      containers: [{name: x, image: y}]\n",
	}
	for name, tmpl := range cases {
		t.Run(name, func(t *testing.T) {
			c := &fakeK8sClient{configMaps: map[string]map[string]string{JobTemplateName: {TemplateConfigMapKey: tmpl}}}
			d := NewK8sDriverWithClient(c, "sdp-workflow")
			_, err := d.Launch(context.Background(), sampleExecJob())
			if err == nil {
				t.Fatalf("expected error, got none")
			}
			if len(c.jobs) != 0 {
				t.Errorf("job must not be created on template error")
			}
			if len(c.secrets) != 0 {
				t.Errorf("secret must not be created on template error")
			}
		})
	}
}

// TestLaunch_ConfigMapMissingKeyFails: ConfigMap present without the
// template key is a misconfiguration, not "no template".
func TestLaunch_ConfigMapMissingKeyFails(t *testing.T) {
	c := &fakeK8sClient{configMaps: map[string]map[string]string{JobTemplateName: {"other": "x"}}}
	d := NewK8sDriverWithClient(c, "sdp-workflow")
	if _, err := d.Launch(context.Background(), sampleExecJob()); err == nil {
		t.Fatalf("expected error for missing template key")
	}
}

// TestLaunch_ConfigMapGetErrorSurfaced: an API error reading the ConfigMap
// (e.g. RBAC regression) must surface, not fall back silently.
func TestLaunch_ConfigMapGetErrorSurfaced(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "", Resource: "configmaps"}, JobTemplateName, errors.New("denied"))
	c := &fakeK8sClient{getErr: forbidden}
	d := NewK8sDriverWithClient(c, "sdp-workflow")
	if _, err := d.Launch(context.Background(), sampleExecJob()); err == nil {
		t.Fatalf("expected error for configmap get failure")
	}
}

// TestDefaultJobMatchesContract: the built-in default is just
// applyContract on a bare skeleton — verify it satisfies every invariant.
func TestDefaultJobMatchesContract(t *testing.T) {
	ej := sampleExecJob()
	job := defaultJob("sdp-exec-x", "sdp-workflow", ej)
	assertExecContract(t, job, ej)
}

func assertExecContract(t *testing.T, job *batchv1.Job, ej ExecutableJob) {
	t.Helper()
	if job.APIVersion != "batch/v1" || job.Kind != "Job" {
		t.Errorf("type meta = %s/%s", job.APIVersion, job.Kind)
	}
	if job.Namespace != "sdp-workflow" {
		t.Errorf("namespace = %s", job.Namespace)
	}
	if job.Labels[resourceLabel] == "" {
		t.Errorf("resource label missing")
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Errorf("backoffLimit = %v, want 0", job.Spec.BackoffLimit)
	}
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != 3600 {
		t.Errorf("ttl = %v, want 3600", job.Spec.TTLSecondsAfterFinished)
	}
	if job.Spec.Completions == nil || *job.Spec.Completions != 1 || job.Spec.Parallelism == nil || *job.Spec.Parallelism != 1 {
		t.Errorf("completions/parallelism must be 1/1")
	}
	if job.Spec.Selector != nil || job.Spec.ManualSelector != nil {
		t.Errorf("selector must be unset")
	}
	pod := job.Spec.Template.Spec
	if pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy = %s", pod.RestartPolicy)
	}
	if len(pod.Containers) == 0 {
		t.Fatalf("no containers")
	}
	main := pod.Containers[0]
	if main.Name != executorContainerName {
		t.Errorf("container name = %s", main.Name)
	}
	if main.Image != ej.Image {
		t.Errorf("image = %s, want %s", main.Image, ej.Image)
	}
	for _, e := range executorEnv(ej) {
		if got := envValueT(t, main, e.Name); got != e.Value {
			t.Errorf("env %s = %q, want %q", e.Name, got, e.Value)
		}
	}
	var connVol *corev1.Volume
	for i := range pod.Volumes {
		if pod.Volumes[i].Name == "conn" {
			connVol = &pod.Volumes[i]
		}
	}
	if connVol == nil || connVol.VolumeSource.Secret == nil || connVol.VolumeSource.Secret.SecretName != job.Name {
		t.Fatalf("conn secret volume must reference the Job's own name: %+v", connVol)
	}
	found := false
	for _, m := range main.VolumeMounts {
		if m.Name == "conn" {
			found = true
			if m.MountPath != ConnDir || !m.ReadOnly {
				t.Errorf("conn mount = %+v", m)
			}
		}
	}
	if !found {
		t.Errorf("conn mount missing on main container")
	}
}

// envValue returns the value of name, or "" if absent. It fails the test if
// the name appears more than once: contract env must be unique.
func envValueT(t *testing.T, c corev1.Container, name string) string {
	t.Helper()
	value, hits := "", 0
	for _, e := range c.Env {
		if e.Name == name {
			value, hits = e.Value, hits+1
		}
	}
	if hits > 1 {
		t.Errorf("env %s appears %d times, must be unique", name, hits)
	}
	return value
}

func envValue(c corev1.Container, name string) string {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}
