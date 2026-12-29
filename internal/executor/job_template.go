package executor

// job_template.go turns an operator-editable Job template (ConfigMap) into
// the concrete Job the driver submits. The template is the operator's knob
// for pod-shape concerns (resources, node placement, image pull secrets,
// service account, security context, extra env/volumes); the executor owns
// the identity and contract fields and always rewrites them after parsing.

import (
	"context"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// TemplateConfigMapKey is the ConfigMap data key holding the Job template.
const TemplateConfigMapKey = "template"

// JobTemplateName is the ConfigMap name the driver reads the template from.
// It is a fixed name inside the hub namespace (chart-owned).
const JobTemplateName = "sdp-exec-job-template"

// executorContainerName is the name of the container the executor treats as
// the main executor (container[0] of the template).
const executorContainerName = "executor"

// ConnDir is where the task-scoped connection Secret is mounted inside the
// exec container. It mirrors execmode.ConnDir (the container-side reader);
// the two must stay equal — the execmode package cannot be imported here
// without an import cycle, so the value is duplicated by contract.
const ConnDir = "/var/run/sdp/conn"

// jobTemplateSource reads the Job template. The in-cluster implementation
// reads a ConfigMap; tests use a static source.
type jobTemplateSource interface {
	// Get returns the raw template bytes. A "not found" outcome returns
	// (nil, nil) so the driver falls back to the built-in default.
	Get(ctx context.Context) ([]byte, error)
}

// parseJobTemplate decodes the operator template into a Job skeleton. It
// rejects anything that is not a single Job document with at least one
// container so a corrupted ConfigMap cannot make the driver submit
// unexpected objects.
func parseJobTemplate(raw []byte) (*batchv1.Job, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, fmt.Errorf("exec job template is empty")
	}
	var job batchv1.Job
	if err := yaml.Unmarshal(raw, &job); err != nil {
		return nil, fmt.Errorf("exec job template: %w", err)
	}
	if job.Kind != "" && job.Kind != "Job" {
		return nil, fmt.Errorf("exec job template: kind must be Job, got %q", job.Kind)
	}
	if len(job.Spec.Template.Spec.Containers) == 0 {
		return nil, fmt.Errorf("exec job template: no containers defined")
	}
	return &job, nil
}

// stripVolume removes the named volume from a pod spec (no-op if absent).
func stripVolume(pod *corev1.PodSpec, name string) {
	out := pod.Volumes[:0]
	for _, v := range pod.Volumes {
		if v.Name != name {
			out = append(out, v)
		}
	}
	pod.Volumes = out
}

// stripMount removes the named mount from a container (no-op if absent).
func stripMount(c *corev1.Container, name string) {
	out := c.VolumeMounts[:0]
	for _, m := range c.VolumeMounts {
		if m.Name != name {
			out = append(out, m)
		}
	}
	c.VolumeMounts = out
}

// stripEnvNames removes every env entry whose name matches one of keep's
// names; the entries in keep themselves are not added here.
func stripEnvNames(env, keep []corev1.EnvVar) []corev1.EnvVar {
	owned := make(map[string]struct{}, len(keep))
	for _, e := range keep {
		owned[e.Name] = struct{}{}
	}
	out := env[:0]
	for _, e := range env {
		if _, hit := owned[e.Name]; !hit {
			out = append(out, e)
		}
	}
	return out
}

// applyContract rewrites the identity and execution-contract fields on top
// of the operator template. Everything else the operator wrote is kept.
//
// Fields the executor owns (never inherited from the template):
//   - metadata.name / namespace / labels: the name is the Job|Secret pairing
//     key and the reaper's lookup key; the label is the delete selector.
//   - spec.selector / manualSelector / completions / parallelism: one Job
//     runs exactly one pod; a k8s-side retry or fan-out would re-run a Job
//     whose callback token was already consumed.
//   - spec.backoffLimit: must be 0 — the hub owns retries.
//   - spec.template.spec.restartPolicy: Never, for the same reason.
//   - container[0].name/image/env and the conn volume/mount: the env block
//     carries the per-run callback credential and the Secret mount carries
//     the target connection material. These are the exec contract.
//   - ttlSecondsAfterFinished: the executor deletes Jobs explicitly on
//     terminal callback; the TTL is only a backstop and must stay bounded.
func applyContract(job *batchv1.Job, name, namespace string, ej ExecutableJob) error {
	job.APIVersion = "batch/v1"
	job.Kind = "Job"

	if job.Spec.Selector != nil || job.Spec.ManualSelector != nil {
		return fmt.Errorf("exec job template: spec.selector / manualSelector are executor-owned")
	}
	one := int32(1)
	if job.Spec.Completions != nil && *job.Spec.Completions != 1 {
		return fmt.Errorf("exec job template: completions must be 1")
	}
	if job.Spec.Parallelism != nil && *job.Spec.Parallelism != 1 {
		return fmt.Errorf("exec job template: parallelism must be 1")
	}
	job.Spec.Completions = &one
	job.Spec.Parallelism = &one
	job.Spec.BackoffLimit = new(int32)
	job.Spec.TTLSecondsAfterFinished = ptrInt32(3600)

	// Operator annotations survive; name/namespace/labels are rewritten.
	annotations := job.Annotations
	job.ObjectMeta = metav1.ObjectMeta{
		Name:        name,
		Namespace:   namespace,
		Labels:      map[string]string{resourceLabel: name},
		Annotations: annotations,
	}
	job.Spec.Template.ObjectMeta = metav1.ObjectMeta{
		Labels:      map[string]string{resourceLabel: name},
		Annotations: job.Spec.Template.ObjectMeta.Annotations,
	}

	pod := &job.Spec.Template.Spec
	pod.RestartPolicy = corev1.RestartPolicyNever

	// The conn Secret is executor-owned: drop any operator volume/mount that
	// collides with it, then add ours.
	stripVolume(pod, "conn")
	for i := range pod.Containers {
		stripMount(&pod.Containers[i], "conn")
	}
	if len(pod.Containers) == 0 {
		return fmt.Errorf("exec job template: no containers after contract apply")
	}
	main := &pod.Containers[0]
	main.Name = executorContainerName
	main.Image = ej.Image
	main.ImagePullPolicy = corev1.PullIfNotPresent
	// Contract env is executor-owned: strip any operator entry with the same
	// name first so the block never carries duplicates (kubelet resolves
	// duplicate env by last-wins, which would make the outcome depend on
	// append order rather than on the contract).
	contractEnv := executorEnv(ej)
	main.Env = stripEnvNames(main.Env, contractEnv)
	main.Env = append(main.Env, contractEnv...)
	main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{
		Name:      "conn",
		MountPath: ConnDir,
		ReadOnly:  true,
	})

	var mode int32 = 0o400
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name: "conn",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: name, DefaultMode: &mode},
		},
	})
	return nil
}

// executorEnv is the per-run env block the exec container depends on. The
// container reads these at startup; missing any of the first three makes it
// exit 2 without reporting (execmode run.go).
func executorEnv(ej ExecutableJob) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "SDP_CALLBACK_BASE", Value: ej.CallbackBase},
		{Name: "SDP_RUN_TOKEN", Value: ej.Token},
		{Name: "SDP_RUN_ID", Value: ej.PipelineRunID.String()},
		{Name: "SDP_DISPATCH_JOB_ID", Value: ej.JobID.String()},
		{Name: "SDP_ENV_ID", Value: ej.EnvironmentID.String()},
		{Name: "SDP_ENV_TYPE", Value: string(ej.ExecKind)},
		// The exec image carries helm and kubectl; Release task Jobs reuse it
		// as their container image so no separate helm/kubectl image has to
		// exist in the registry (execmode reads SDP_EXEC_IMAGE as the default).
		{Name: "SDP_EXEC_IMAGE", Value: ej.Image},
	}
}

// buildJobFromTemplate renders the operator template with the contract
// fields applied. raw == nil means "no template configured" and yields the
// built-in default shape.
func buildJobFromTemplate(raw []byte, name, namespace string, ej ExecutableJob) (*batchv1.Job, error) {
	if raw == nil {
		return defaultJob(name, namespace, ej), nil
	}
	job, err := parseJobTemplate(raw)
	if err != nil {
		return nil, err
	}
	if err := applyContract(job, name, namespace, ej); err != nil {
		return nil, err
	}
	return job, nil
}

// defaultJob is the built-in Job shape used when no template is configured.
// It must stay byte-for-byte equivalent to the chart's shipped template so
// a missing ConfigMap never changes pod shape.
func defaultJob(name, namespace string, ej ExecutableJob) *batchv1.Job {
	job := &batchv1.Job{
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: executorContainerName}},
				},
			},
		},
	}
	// applyContract cannot fail on this skeleton: no selector, nil
	// completions/parallelism, one container.
	_ = applyContract(job, name, namespace, ej)
	return job
}
