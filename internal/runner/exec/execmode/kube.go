package execmode

// Kubernetes exec path (PLANS #41 / HUB-CONTROL-PLANE §3.6): the single-use
// base-cluster Job connects to the TARGET cluster with the mounted kubeconfig
// and submits one short-lived task Job per task. No CRD/CR/controller is
// installed or watched in the target cluster — the hub table is the only
// state machine and every task Job disappears when it finishes.

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	sdpv1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/jobbuild"
)

const (
	// segmentNS is where task Jobs land on the target cluster. The platform
	// owns no namespace there: `default` always exists, so a target cluster
	// never has to be prepared for the platform's sake.
	segmentNS = "default"
)

// pollInterval is how often a task Job is polled for its verdict. It is a
// variable only so tests can shorten it; production code never writes it.
var pollInterval = 2 * time.Second

// runKubernetes executes the segment directly against the target API server.
// paused=true means the segment reached an approval gate and must not report a
// terminal run phase — the hub will enqueue the resume segment after a human
// decision.
func runKubernetes(ctx context.Context, m *connMaterial, cb *CallbackClient) (bool, error) {
	p := m.Payload
	if len(m.Kubeconfig) == 0 {
		return false, fmt.Errorf("execmode: kubernetes target but no kubeconfig material mounted")
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(m.Kubeconfig)
	if err != nil {
		return false, fmt.Errorf("execmode: parse kubeconfig: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return false, fmt.Errorf("execmode: target clientset: %w", err)
	}

	ns := p.Namespace
	if ns == "" {
		ns = segmentNS
	}
	// The builder reads its pod-shape knobs from the exec container env so the
	// chart (not code) owns them; CA material is passed in because it is
	// per-connection state, not env.
	builder := newTargetJobBuilder(m.CAPEM)
	if err := ensureNamespace(ctx, clientset, ns); err != nil {
		return false, describeTargetFailure(err, cfg.Host, ns)
	}
	if builder.HubCABundle != "" {
		if err := ensureHubCAConfigMap(ctx, clientset, ns, builder.HubCABundle); err != nil {
			return false, describeTargetFailure(err, cfg.Host, ns)
		}
	}

	summary := newTaskSummary(p.Spec.Tasks, p.ResumeFrom...)
	paused := false
	for {
		batch, gatePaused, nerr := nextReady(p.Spec.Tasks, summary)
		if nerr != nil {
			for _, t := range p.Spec.Tasks {
				summary.failIfPending(t.Name, "upstream dependency failed")
			}
			break
		}
		if len(batch) == 0 {
			paused = gatePaused
			break
		}
		// The target API is the concurrency boundary. Keep one Job per task
		// observable and cancellable rather than fanning out inside the base Job.
		for _, task := range batch {
			runTargetTask(ctx, clientset, builder, p, m.Kubeconfig, ns, task, summary, cb)
		}
	}

	phase := sdpv1.PipelineRunSucceeded
	msg := "segment complete"
	if summary.failedAny() {
		phase = sdpv1.PipelineRunFailed
		msg = "segment failed"
	} else if paused {
		phase = sdpv1.PipelineRunRunning
		msg = "paused at approval gate"
	}
	return paused, cb.Send(sdpv1.MessageStatusUpdate, summary.statusFrame(p, phase, msg))
}

// runTargetTask creates one target-cluster Job from the shared JobBuilder,
// waits for its verdict, deletes it, and refluxes the task phase. A non-zero
// Job outcome is a task failure; hub orchestrator owns retries via ResumeFrom.
// newTargetJobBuilder builds the JobBuilder used for target-side task Jobs,
// starting from the package defaults so tests exercise the same baseline as
// production, then applying the exec-container env overrides. caPEM is the
// hub CA the task pods trust when calling back (empty = system trust pool).
func newTargetJobBuilder(caPEM []byte) *jobbuild.JobBuilder {
	builder := jobbuild.NewJobBuilder()
	// All four tool images resolve the same way (SDP_JOB_IMAGE_<TOOL>, else
	// SDP_EXEC_IMAGE, else the constant): the exec image carries git, curl, sh,
	// helm and kubectl, so a hub without a dedicated tool-image registry can
	// run checkout / consume init containers as well as Release tasks.
	builder.GitImage = envOr("SDP_JOB_IMAGE_GIT", envOr("SDP_EXEC_IMAGE", jobbuild.DefaultGitImage))
	builder.ArtifactImage = envOr("SDP_JOB_IMAGE_ARTIFACT", envOr("SDP_EXEC_IMAGE", jobbuild.DefaultArtifactImage))
	builder.HelmImage = envOr("SDP_JOB_IMAGE_HELM", envOr("SDP_EXEC_IMAGE", jobbuild.DefaultHelmImage))
	builder.KubectlImage = envOr("SDP_JOB_IMAGE_KUBECTL", envOr("SDP_EXEC_IMAGE", jobbuild.DefaultKubectlImage))
	builder.HubBaseURL = envOr("SDP_HUB_BASE_URL", "https://hub.sdp-workflow.svc:8080")
	builder.HubCABundle = string(caPEM)
	builder.HardenTaskContainers = envOr("SDP_TASK_HARDEN", "true") != "false"
	builder.TaskImagePullSecrets = parsePullSecrets(os.Getenv("SDP_TASK_IMAGE_PULL_SECRETS"))
	// Platform-default resources for target-side task Jobs (hub#106). The four
	// values arrive as exec-container env from the chart; a task spec that
	// declares its own resources wins over them (jobbuild.mergeResourceDefaults).
	builder.DefaultTaskResources = jobbuild.ParseDefaultTaskResources(
		os.Getenv("SDP_TASK_CPU_REQUEST"), os.Getenv("SDP_TASK_MEMORY_REQUEST"),
		os.Getenv("SDP_TASK_CPU_LIMIT"), os.Getenv("SDP_TASK_MEMORY_LIMIT"))
	return builder
}

// parsePullSecrets turns the comma-separated SDP_TASK_IMAGE_PULL_SECRETS
// value into pod-spec references. Blank segments are dropped so a trailing
// comma never becomes a Secret named "".
func parsePullSecrets(raw string) []corev1.LocalObjectReference {
	if raw == "" {
		return nil
	}
	var out []corev1.LocalObjectReference
	for _, name := range strings.Split(raw, ",") {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, corev1.LocalObjectReference{Name: name})
		}
	}
	return out
}

func runTargetTask(ctx context.Context, clientset kubernetes.Interface, builder *jobbuild.JobBuilder, p sdpv1.ApplyPipelineRunPayload, kubeconfig []byte, ns string, task sdpv1.PipelineTaskSpec, summary *runSummary, cb *CallbackClient) {
	job := builder.Build(syntheticTaskRun(p, ns, task))
	defer func() {
		_ = clientset.BatchV1().Jobs(ns).Delete(ctx, job.Name, taskJobDeleteOptions())
	}()
	// A rerun segment reuses the deterministic name; clear the old Job first
	// so a completed predecessor cannot be mistaken for this attempt.
	if err := clientset.BatchV1().Jobs(ns).Delete(ctx, job.Name, taskJobDeleteOptions()); err != nil && !apierrors.IsNotFound(err) {
		if apierrors.IsForbidden(err) {
			// Without delete the Create below collides with the old Job and
			// fails as AlreadyExists, which hides the real cause.
			summary.failIfPending(task.Name, describeForbidden(err, ns, "jobs.batch", "delete").Error())
			reportTaskFrame(p, summary, cb, task.Name)
			return
		}
		// A transient failure is not fatal — Create below reports its own
		// outcome — but leave a trace so a later AlreadyExists can be
		// traced back to it.
		log.Printf("execmode: delete stale task job %s/%s: %v", ns, job.Name, err)
	}
	created, err := clientset.BatchV1().Jobs(ns).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		summary.failIfPending(task.Name, fmt.Sprintf("create task job: %v", describeForbidden(err, ns, "jobs.batch", "create")))
		reportTaskFrame(p, summary, cb, task.Name)
		return
	}
	// Only a Release task mounts the kubeconfig Secret (see jobbuild.volumes),
	// so only a Release task gets the credential written into the target
	// namespace. Writing it for Build / Test would put the credential on disk
	// there for no reason. The Secret is written right after the Job exists so
	// it can carry the Job as owner and be collected with it. The pod waits in
	// ContainerCreating until the volume source shows up, so the ordering is
	// safe.
	if task.Type == sdpv1.TaskTypeRelease {
		if err := ensureKubeconfigSecret(ctx, clientset, ns, jobbuild.KubeconfigSecretName(job.Name), kubeconfig, created); err != nil {
			summary.failIfPending(task.Name, fmt.Sprintf("create kubeconfig secret: %v", err))
			reportTaskFrame(p, summary, cb, task.Name)
			return
		}
	}
	// The Job exists: report the task as in flight now rather than at its
	// end, so a long-running task does not keep the run at Pending.
	summary.markRunning(task.Name)
	reportTaskFrame(p, summary, cb, task.Name)

	deadlineCtx := ctx
	cancel := func() {}
	if task.TimeoutSeconds > 0 {
		deadlineCtx, cancel = context.WithTimeout(ctx, time.Duration(task.TimeoutSeconds)*time.Second)
	}
	// Tail the task pod's main container and stream chunks back to the hub.
	// The container name is taken from the Job spec ("main" for Build/Test,
	// "release" for Release) rather than assumed. The deferred drain runs
	// before the outer Job-deletion defer (LIFO), so teardown never truncates
	// the task's log output.
	mainContainer := ""
	if cs := job.Spec.Template.Spec.Containers; len(cs) > 0 {
		mainContainer = cs[0].Name
	}
	tailDone := make(chan struct{})
	go func() {
		defer close(tailDone)
		tailPodLogs(deadlineCtx, clientset, ns, job.Name, mainContainer, p, task.Name, cb)
	}()
	defer func() {
		select {
		case <-tailDone:
		case <-time.After(5 * time.Second):
			cancel()
			<-tailDone
		}
	}()

	for {
		select {
		case <-deadlineCtx.Done():
			summary.failIfPending(task.Name, "task job timed out or cancelled")
			reportTaskFrame(p, summary, cb, task.Name)
			return
		case <-time.After(pollInterval):
		}
		current, err := clientset.BatchV1().Jobs(ns).Get(deadlineCtx, job.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				summary.failIfPending(task.Name, "task job disappeared before reporting a verdict")
				reportTaskFrame(p, summary, cb, task.Name)
				return
			}
			continue
		}
		if current.Status.Succeeded > 0 {
			summary.succeed(task.Name)
			reportTaskFrame(p, summary, cb, task.Name)
			return
		}
		if current.Status.Failed > 0 {
			summary.failIfPending(task.Name, fmt.Sprintf("task job failed (%d)", current.Status.Failed))
			reportTaskFrame(p, summary, cb, task.Name)
			return
		}
	}
}

// tailPodLogs follows the Job's main container (Containers[0] — "main" for
// Build/Test tasks, "release" for Release) and ships its output as
// MessageLogChunk frames. The pod is found by the Job's standard job-name
// label; GetLogs is retried while the container is still starting.
func tailPodLogs(ctx context.Context, clientset kubernetes.Interface, ns, jobName, container string, p sdpv1.ApplyPipelineRunPayload, taskName string, cb *CallbackClient) {
	var podName string
	for {
		pods, err := clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + jobName})
		if err == nil {
			for _, pod := range pods.Items {
				if pod.Status.Phase != corev1.PodPending {
					podName = pod.Name
					break
				}
			}
		}
		if podName != "" {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
	var stream io.ReadCloser
	for {
		req := clientset.CoreV1().Pods(ns).GetLogs(podName, &corev1.PodLogOptions{Container: container, Follow: true})
		var err error
		stream, err = req.Stream(ctx)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
	defer stream.Close()
	var wg sync.WaitGroup
	wg.Add(1)
	go streamToChunks(&wg, stream, "stdout", taskName, p, cb)
	wg.Wait()
}

func reportTaskFrame(p sdpv1.ApplyPipelineRunPayload, summary *runSummary, cb *CallbackClient, task string) {
	phase := sdpv1.PipelineRunRunning
	if summary.failedAny() {
		phase = sdpv1.PipelineRunFailed
	}
	if err := cb.Send(sdpv1.MessageStatusUpdate, summary.statusFrame(p, phase, summary.messageFor(task))); err != nil {
		log.Printf("execmode: task status report for %q failed: %v", task, err)
	}
}

// syntheticTaskRun gives JobBuilder the same TaskRun shape the controller used
// to construct from a CR — without ever writing that CR to the target cluster.
func syntheticTaskRun(p sdpv1.ApplyPipelineRunPayload, ns string, task sdpv1.PipelineTaskSpec) *sdpv1.TaskRun {
	repo := task.Repo
	if repo == nil {
		repo = p.Spec.Repo
	}
	return &sdpv1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskJobName(p, task),
			Namespace: ns,
		},
		Spec: sdpv1.TaskRunSpec{
			PipelineRunRef: p.Name,
			TaskName:       task.Name,
			Type:           task.Type,
			Image:          task.Image,
			ScriptPath:     task.ScriptPath,
			ScriptArgs:     task.ScriptArgs,
			Command:        task.Command,
			Args:           task.Args,
			Repo:           repo,
			Produces:       task.Produces,
			Consumes:       task.Consumes,
			Namespace:      ns,
			RetryPolicy:    task.RetryPolicy,
			TimeoutSeconds: task.TimeoutSeconds,
			ReleaseSpec:    task.ReleaseSpec,
			// Canary is hub-owned in S3; the task Job runs the plain release.
			RolloutSpec: nil,
			Params:      p.Spec.Params,
			Privileged:  task.Privileged,
			// hub#106: a task-level declaration is copied as-is. A nil
			// protocol pointer (task never declared resources) stays a zero
			// TaskRunSpec value so jobbuild.mergeResourceDefaults fills it
			// from the platform default.
			Resources:   derefResources(task.Resources),
			HubRunID:    p.RunID,
			HubRunToken: p.RunToken,
		},
	}
}

// derefResources turns the optional protocol pointer into the TaskRunSpec
// value: nil → zero value (= apply platform defaults); non-nil → a copy, so
// the Job builder can never mutate the payload shared across tasks.
func derefResources(r *corev1.ResourceRequirements) corev1.ResourceRequirements {
	if r == nil {
		return corev1.ResourceRequirements{}
	}
	return *r.DeepCopy()
}

// taskJobName derives the target-cluster Job name for one task. The segment
// suffix (first 8 chars of SDP_DISPATCH_JOB_ID) keeps a rerun's Job from
// colliding with the previous segment's Job of the same name while that one
// is still in graceful deletion; it is empty only when the env is absent
// (unit fixtures), which keeps the legacy bare form.
func taskJobName(p sdpv1.ApplyPipelineRunPayload, task sdpv1.PipelineTaskSpec) string {
	seed := p.RunID
	if len(seed) > 8 {
		seed = seed[:8]
	}
	name := fmt.Sprintf("sdp-task-%s-%s", seed, sanitizeName(task.Name))
	if seg := segmentSuffix(); seg != "" {
		name += "-" + seg
	}
	return name
}

// segmentSuffix returns the short segment identity used in Job names, or
// "" when SDP_DISPATCH_JOB_ID is unset.
func segmentSuffix() string {
	id := os.Getenv("SDP_DISPATCH_JOB_ID")
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	for strings.Contains(out, "--") {
		out = strings.ReplaceAll(out, "--", "-")
	}
	if out == "" {
		return "task"
	}
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

// describeTargetFailure classifies the error from the exec path's first
// call to the target API server. Forbidden keeps the permission guidance
// (describeForbidden already phrased it); every other failure — refused,
// TLS, timeout, non-JSON reply — is a failure to reach the target, and is
// reported as one, because the client-go text alone ("couldn't get
// version/kind; json parse error") sends the operator hunting for a
// kubeconfig or hub defect. host is redacted before it is printed.
func describeTargetFailure(err error, host, ns string) error {
	if apierrors.IsForbidden(err) {
		// ensureHubCAConfigMap has already phrased its own Forbidden errors
		// with the exact verb; wrapping again would duplicate the guidance.
		// A raw Forbidden that reaches here by another path still gets the
		// generic phrasing so the operator never sees the bare server text.
		if strings.Contains(err.Error(), "credential identity lacks") {
			return fmt.Errorf("execmode: hub CA configmap: %w", err)
		}
		return fmt.Errorf("execmode: hub CA configmap: %w", describeForbidden(err, ns, "configmaps", "get/create/update"))
	}
	return fmt.Errorf("execmode: cannot reach target environment (kubeconfig server %s, namespace %q): %w", redactHost(host), ns, err)
}

// redactHost strips userinfo from an API server URL before it reaches an
// error message. A kubeconfig may carry basic-auth credentials in the
// server line (https://user:pass@host), and the run message is persisted
// and shown in the console; clientcmd copies the server string verbatim
// into rest.Config.Host. Unparseable input is returned as-is so a
// malformed address still appears in the message.
func redactHost(host string) string {
	u, err := url.Parse(host)
	if err != nil {
		return host
	}
	return u.Redacted()
}

// describeForbidden turns an API-server Forbidden into a message that names
// the credential's identity, the namespace and the verb it lacks. The raw
// server text ("configmaps "sdp-hub-ca" is forbidden: ... cannot get
// resource ...") reads like a hub defect; the exec Job acts as whatever
// identity the user-supplied kubeconfig carries, so the fix is on the
// credential, not in hub. Non-forbidden errors pass through unchanged.
func describeForbidden(err error, ns, resource, verb string) error {
	if !apierrors.IsForbidden(err) {
		return err
	}
	// The server's own text carries the subject and the API group, which
	// is exactly what the target cluster's administrator needs to see.
	return fmt.Errorf(
		"credential identity lacks %s on %s in namespace %q — the target kubeconfig's identity (not hub) must be granted this permission by the target cluster's administrator: %w",
		verb, resource, ns, err)
}

func ensureHubCAConfigMap(ctx context.Context, clientset kubernetes.Interface, ns, bundle string) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: jobbuild.HubCAConfigMapName, Namespace: ns},
		Data:       map[string]string{jobbuild.HubCAKey: bundle},
	}
	_, err := clientset.CoreV1().ConfigMaps(ns).Get(ctx, jobbuild.HubCAConfigMapName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// Get answered NotFound, so get is permitted; only create can be
		// what the identity lacks here.
		_, err = clientset.CoreV1().ConfigMaps(ns).Create(ctx, cm, metav1.CreateOptions{})
		return describeForbidden(err, ns, "configmaps", "create")
	}
	if err != nil {
		return describeForbidden(err, ns, "configmaps", "get")
	}
	_, err = clientset.CoreV1().ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{})
	return describeForbidden(err, ns, "configmaps", "update")
}

// ensureNamespace creates the segment namespace on the target cluster when it
// is missing. The exec Job acts as the identity of the user-supplied
// kubeconfig; a namespace that does not exist yet is the normal first-run
// state, not an environment defect, so it is created here rather than
// reported.
func ensureNamespace(ctx context.Context, clientset kubernetes.Interface, ns string) error {
	_, err := clientset.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return describeForbidden(err, ns, "namespaces", "get")
	}
	_, err = clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: ns},
	}, metav1.CreateOptions{})
	return describeForbidden(err, ns, "namespaces", "create")
}

// ensureKubeconfigSecret writes the target kubeconfig into a Secret in the
// task namespace so the task Job's helm / kubectl containers act with the
// kubeconfig identity. The bytes are passed through verbatim — the same
// material the exec container mounted — so the task Job sees exactly the
// credential the administrator supplied. The Secret is owned by the Job that
// mounts it and is garbage-collected with it.
func ensureKubeconfigSecret(ctx context.Context, clientset kubernetes.Interface, ns, name string, kubeconfig []byte, owner *batchv1.Job) error {
	if len(kubeconfig) == 0 {
		return fmt.Errorf("execmode: kubernetes target but no kubeconfig material mounted")
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       ns,
			OwnerReferences: []metav1.OwnerReference{jobOwnerReference(owner)},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"kubeconfig": kubeconfig},
	}
	_, err := clientset.CoreV1().Secrets(ns).Create(ctx, secret, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		err = clientset.CoreV1().Secrets(ns).Delete(ctx, name, metav1.DeleteOptions{})
		if err != nil {
			return describeForbidden(err, ns, "secrets", "delete")
		}
		_, err = clientset.CoreV1().Secrets(ns).Create(ctx, secret, metav1.CreateOptions{})
	}
	return describeForbidden(err, ns, "secrets", "create")
}

// taskJobDeleteOptions removes a task Job together with everything it owns.
// Without an explicit policy the API server keeps the Job's pods (and any
// dependent that carried the Job as owner, such as the kubeconfig Secret)
// after the Job itself is gone, which leaves orphaned pods and credentials
// in the target namespace. Background propagation deletes the dependents
// after the owner, so nothing outlives the task.
func taskJobDeleteOptions() metav1.DeleteOptions {
	policy := metav1.DeletePropagationBackground
	return metav1.DeleteOptions{PropagationPolicy: &policy}
}

// jobOwnerReference marks the task Job as the owner of a dependent object so
// the dependent is garbage-collected when the Job is deleted.
func jobOwnerReference(job *batchv1.Job) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Name:       job.Name,
		UID:        job.UID,
		Controller: &controller,
	}
}
