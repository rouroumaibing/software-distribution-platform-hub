package executor

import (
	"context"
	"encoding/json"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	// GetConfigMap returns the ConfigMap data of the named ConfigMap in the
	// hub namespace. A missing ConfigMap returns (nil, nil).
	GetConfigMap(ctx context.Context, ns, name string) (map[string]string, error)
	// JobExists reports whether the named Job exists in ns. Only a real
	// NotFound answer is (false, nil); every other error is returned.
	JobExists(ctx context.Context, ns, name string) (bool, error)
}

// resourceLabel identifies executor-owned cluster resources: the delete path
// removes Job and Secret by this label, never by broad selectors.
const resourceLabel = "sdp.io/executor-job"

// K8sDriver launches execution Jobs on the hub's own cluster via in-cluster
// credentials. Target connection material rides a task-scoped Secret mounted
// into the Job; the Secret shares the Job's name and lifetime.
//
// The Job's pod shape comes from the operator-editable template ConfigMap
// (JobTemplateName) when present; otherwise the built-in default is used.
// Identity and contract fields are always rewritten by the executor.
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

type inClusterClient struct{ cs kubernetes.Interface }

func (c *inClusterClient) CreateSecret(ctx context.Context, ns string, secret *corev1.Secret) error {
	_, err := c.cs.CoreV1().Secrets(ns).Create(ctx, secret, metav1.CreateOptions{})
	return err
}

func (c *inClusterClient) CreateJob(ctx context.Context, ns string, job *batchv1.Job) error {
	_, err := c.cs.BatchV1().Jobs(ns).Create(ctx, job, metav1.CreateOptions{})
	return err
}

func (c *inClusterClient) GetConfigMap(ctx context.Context, ns, name string) (map[string]string, error) {
	cm, err := c.cs.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return cm.Data, nil
}

func (c *inClusterClient) DeleteJobAndSecret(ctx context.Context, ns, name string) error {
	// A missing Job is not an error here: the pair is deleted as a unit and
	// the Job may already have been collected (TTL after finished, node
	// drain) while the Secret — which carries no owner reference — is still
	// there. Bailing on the Job's NotFound would leave the Secret behind and
	// make the retry's CreateSecret fail with AlreadyExists (hub#113).
	if err := c.cs.BatchV1().Jobs(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete job: %w", err)
	}
	if err := c.cs.CoreV1().Secrets(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete secret: %w", err)
	}
	return nil
}

func (c *inClusterClient) JobExists(ctx context.Context, ns, name string) (bool, error) {
	_, err := c.cs.BatchV1().Jobs(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Launch creates the task-scoped Secret and the exec Job. Job and Secret
// share one name so the cleanup path is a single delete pair; the
// ttlSecondsAfterFinished is a backstop only — the executor removes both
// explicitly on terminal callback or reap.
//
// The Job is rendered from the operator template ConfigMap when that ConfigMap
// exists and parses; a missing ConfigMap yields the built-in default shape.
// A template that exists but is invalid fails the launch loudly (the row
// goes to failed with the parse error) rather than silently ignoring the
// operator's configuration.
func (d *K8sDriver) Launch(ctx context.Context, job ExecutableJob) (PodRef, error) {
	name := execResourceName(job.JobID)
	secret, err := d.buildSecret(name, job)
	if err != nil {
		return PodRef{}, fmt.Errorf("executor: build secret: %w", err)
	}
	raw, err := d.template(ctx)
	if err != nil {
		return PodRef{}, fmt.Errorf("executor: read job template: %w", err)
	}
	built, err := buildJobFromTemplate(raw, name, d.namespace, job)
	if err != nil {
		return PodRef{}, err
	}
	if err := d.client.CreateSecret(ctx, d.namespace, secret); err != nil {
		return PodRef{}, fmt.Errorf("executor: create secret: %w", err)
	}
	if err := d.client.CreateJob(ctx, d.namespace, built); err != nil {
		// Roll the secret back so a failed launch leaves nothing behind.
		_ = d.client.DeleteJobAndSecret(ctx, d.namespace, name)
		return PodRef{}, fmt.Errorf("executor: create job: %w", err)
	}
	return PodRef{Namespace: d.namespace, Name: name}, nil
}

// template reads the Job template ConfigMap. A missing ConfigMap returns
// (nil, nil) so the driver uses the built-in default; any other read error
// is surfaced (never silently ignored — a RBAC regression would otherwise
// mask as "no template").
func (d *K8sDriver) template(ctx context.Context) ([]byte, error) {
	data, err := d.client.GetConfigMap(ctx, d.namespace, JobTemplateName)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	if raw, ok := data[TemplateConfigMapKey]; ok {
		return []byte(raw), nil
	}
	return nil, fmt.Errorf("configmap %s has no %q key", JobTemplateName, TemplateConfigMapKey)
}

// Terminate deletes the Job and its task-scoped Secret.
func (d *K8sDriver) Terminate(ctx context.Context, ref PodRef) error {
	if ref.Name == "" {
		return nil
	}
	return d.client.DeleteJobAndSecret(ctx, ref.Namespace, ref.Name)
}

// Exists reports whether the execution Job is still present in the hub
// cluster. The Job is what carries the pod; once it is gone the pod is gone
// too, so a Job lookup is the liveness signal the reaper needs.
func (d *K8sDriver) Exists(ctx context.Context, ref PodRef) (bool, error) {
	if ref.Name == "" {
		return false, nil
	}
	return d.client.JobExists(ctx, ref.Namespace, ref.Name)
}

func execResourceName(jobID fmt.Stringer) string {
	return fmt.Sprintf("sdp-exec-%s", jobID)
}

func (d *K8sDriver) buildSecret(name string, job ExecutableJob) (*corev1.Secret, error) {
	// payload.json carries the dispatch payload verbatim (ApplyPipelineRunPayload:
	// hub-assigned CR name/namespace + the fully resolved spec DAG, runner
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

func ptrInt32(v int32) *int32 { return &v }
