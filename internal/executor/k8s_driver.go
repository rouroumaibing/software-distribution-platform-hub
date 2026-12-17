package executor

import (
	"context"
	"encoding/json"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// K8sClient is the narrow client-go surface the driver needs, so tests run
// against a fake without a cluster.
type K8sClient interface {
	CreateSecret(ctx context.Context, ns string, secret *corev1.Secret) error
	CreateJob(ctx context.Context, ns string, job *batchv1.Job) error
	DeleteJobAndSecret(ctx context.Context, ns, name string) error
}

// resourceLabel identifies executor-owned cluster resources: the delete path
// removes Job and Secret by this label, never by broad selectors.
const resourceLabel = "sdp.io/executor-job"

// K8sDriver launches execution Jobs on the hub's own cluster via in-cluster
// credentials. Target connection material rides a task-scoped Secret mounted
// into the Job; the Secret shares the Job's name and lifetime.
type K8sDriver struct {
	client    K8sClient
	namespace string
}

// NewK8sDriver builds a driver on the pod's in-cluster identity.
func NewK8sDriver(namespace string) (*K8sDriver, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("executor: in-cluster config: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("executor: clientset: %w", err)
	}
	return &K8sDriver{client: &inClusterClient{cs: clientset}, namespace: namespace}, nil
}

// NewK8sDriverWithClient injects the k8s surface (tests).
func NewK8sDriverWithClient(client K8sClient, namespace string) *K8sDriver {
	return &K8sDriver{client: client, namespace: namespace}
}

type inClusterClient struct{ cs *kubernetes.Clientset }

func (c *inClusterClient) CreateSecret(ctx context.Context, ns string, secret *corev1.Secret) error {
	_, err := c.cs.CoreV1().Secrets(ns).Create(ctx, secret, metav1.CreateOptions{})
	return err
}

func (c *inClusterClient) CreateJob(ctx context.Context, ns string, job *batchv1.Job) error {
	_, err := c.cs.BatchV1().Jobs(ns).Create(ctx, job, metav1.CreateOptions{})
	return err
}

func (c *inClusterClient) DeleteJobAndSecret(ctx context.Context, ns, name string) error {
	if err := c.cs.BatchV1().Jobs(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("delete job: %w", err)
	}
	if err := c.cs.CoreV1().Secrets(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("delete secret: %w", err)
	}
	return nil
}

// Launch creates the task-scoped Secret and the runner-image Job. Job and
// Secret share one name so the cleanup path is a single delete pair; the
// ttlSecondsAfterFinished is a backstop only — the executor removes both
// explicitly on terminal callback or reap.
func (d *K8sDriver) Launch(ctx context.Context, job ExecutableJob) (PodRef, error) {
	name := execResourceName(job.JobID)
	secret, err := d.buildSecret(name, job)
	if err != nil {
		return PodRef{}, fmt.Errorf("executor: build secret: %w", err)
	}
	if err := d.client.CreateSecret(ctx, d.namespace, secret); err != nil {
		return PodRef{}, fmt.Errorf("executor: create secret: %w", err)
	}
	if err := d.client.CreateJob(ctx, d.namespace, d.buildJob(name, job)); err != nil {
		// Roll the secret back so a failed launch leaves nothing behind.
		_ = d.client.DeleteJobAndSecret(ctx, d.namespace, name)
		return PodRef{}, fmt.Errorf("executor: create job: %w", err)
	}
	return PodRef{Namespace: d.namespace, Name: name}, nil
}

// Terminate deletes the Job and its task-scoped Secret.
func (d *K8sDriver) Terminate(ctx context.Context, ref PodRef) error {
	if ref.Name == "" {
		return nil
	}
	return d.client.DeleteJobAndSecret(ctx, ref.Namespace, ref.Name)
}

func execResourceName(jobID fmt.Stringer) string {
	return fmt.Sprintf("sdp-exec-%s", jobID)
}

func (d *K8sDriver) buildSecret(name string, job ExecutableJob) (*corev1.Secret, error) {
	// payload.json carries the dispatch payload verbatim (ApplyPipelineRunPayload:
	// hub-assigned CR name/namespace + the fully resolved spec DAG, runnerproto
	// spec.go) — the container executes it in dependency order without
	// re-sorting (RUNNER-INHUB ruling 1). One task-scoped Secret holds both the
	// job input and the connection material so the cleanup path stays a single
	// delete pair.
	data := map[string][]byte{
		"ca.crt":       job.Conn.CA,
		"payload.json": job.Payload,
	}
	switch job.ExecKind {
	case "kubernetes":
		if len(job.Conn.KubeConfig) == 0 {
			return nil, fmt.Errorf("kubernetes exec requires kubeconfig material")
		}
		data["kubeconfig"] = job.Conn.KubeConfig
	case "vm":
		if len(job.Conn.SSHHosts) == 0 {
			return nil, fmt.Errorf("vm exec requires an ssh host inventory")
		}
		if len(job.Conn.SSHKey) > 0 {
			data["ssh_key"] = job.Conn.SSHKey
		}
		if job.Conn.SSHPassword != "" {
			data["ssh_password"] = []byte(job.Conn.SSHPassword)
		}
		if len(job.Conn.SSHKey) == 0 && job.Conn.SSHPassword == "" {
			return nil, fmt.Errorf("vm exec requires key or password material")
		}
		hosts, err := json.Marshal(job.Conn.SSHHosts)
		if err != nil {
			return nil, err
		}
		data["ssh_hosts.json"] = hosts
	default:
		return nil, fmt.Errorf("unknown exec kind %q", job.ExecKind)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: d.namespace,
			Labels:    map[string]string{resourceLabel: name},
		},
		StringData: nil,
		Data:       data,
	}, nil
}

func (d *K8sDriver) buildJob(name string, job ExecutableJob) *batchv1.Job {
	labels := map[string]string{resourceLabel: name}
	env := []corev1.EnvVar{
		{Name: "SDP_CALLBACK_BASE", Value: job.CallbackBase},
		// runner-auth.md §3 naming: the per-run token doubles as the callback
		// credential and the artifact-upload identity (same verification chain).
		{Name: "SDP_RUN_TOKEN", Value: job.Token},
		{Name: "SDP_RUN_ID", Value: job.PipelineRunID.String()},
		{Name: "SDP_DISPATCH_JOB_ID", Value: job.JobID.String()},
		{Name: "SDP_TARGET_ID", Value: job.TargetID.String()},
		{Name: "SDP_ENV_TYPE", Value: string(job.ExecKind)},
	}
	var mode int32 = 0o400
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: d.namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32),
			TTLSecondsAfterFinished: ptrInt32(3600),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{
						Name:            "executor",
						Image:           job.Image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Env:             env,
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "conn",
							MountPath: "/var/run/sdp/conn",
							ReadOnly:  true,
						}},
					}},
					Volumes: []corev1.Volume{{
						Name: "conn",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								SecretName:  name,
								DefaultMode: &mode,
							},
						},
					}},
				},
			},
		},
	}
}

func ptrInt32(v int32) *int32 { return &v }
