package execmode

// Kubernetes exec path (PLANS #41 / HUB-CONTROL-PLANE §3.6): the single-use
// base-cluster Job connects to the TARGET cluster with the mounted kubeconfig
// and submits one short-lived task Job per task. No CRD/CR/controller is
// installed or watched in the target cluster — the hub table is the only
// state machine and every task Job disappears when it finishes.

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	sdpv1alpha1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1alpha1"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/jobbuild"
)

const (
	pollInterval = 2 * time.Second
	// segmentNS is where task Jobs land on the target cluster. The platform
	// owns no namespace there: `default` always exists, so a target cluster
	// never has to be prepared for the platform's sake.
	segmentNS = "default"
)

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
	builder := &jobbuild.JobBuilder{
		GitImage:             envOr("SDP_JOB_IMAGE_GIT", jobbuild.DefaultGitImage),
		ArtifactImage:        envOr("SDP_JOB_IMAGE_ARTIFACT", jobbuild.DefaultArtifactImage),
		HelmImage:            envOr("SDP_JOB_IMAGE_HELM", jobbuild.DefaultHelmImage),
		KubectlImage:         envOr("SDP_JOB_IMAGE_KUBECTL", jobbuild.DefaultKubectlImage),
		HubBaseURL:           envOr("SDP_HUB_BASE_URL", "https://hub.sdp-workflow.svc:8080"),
		HubCABundle:          string(m.CAPEM),
		HardenTaskContainers: envOr("SDP_TASK_HARDEN", "true") != "false",
	}
	if err := ensureNamespace(ctx, clientset, ns); err != nil {
		return false, describeTargetFailure(err, cfg.Host, ns)
	}
	if p.Spec.ServiceAccountName != "" {
		if err := ensureTaskServiceAccount(ctx, clientset, ns, p.Spec.ServiceAccountName); err != nil {
			return false, describeTargetFailure(err, cfg.Host, ns)
		}
	}
	if builder.HubCABundle != "" {
		if err := ensureHubCAConfigMap(ctx, clientset, ns, builder.HubCABundle); err != nil {
			return false, describeTargetFailure(err, cfg.Host, ns)
		}
	}
	// Release tasks act in the target namespace as the task ServiceAccount; a
	// missing Role there surfaces only when helm is already running inside
	// the task Job ("secrets is forbidden"). Diagnose it before launch so
	// the run message names the grant the target administrator must make.
	if sa := p.Spec.ServiceAccountName; sa != "" {
		if err := preflightReleaseRBAC(ctx, clientset, p.Spec.Tasks, sa, ns); err != nil {
			return false, err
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
			runTargetTask(ctx, clientset, builder, p, ns, task, summary, cb)
		}
	}

	phase := sdpv1alpha1.PipelineRunSucceeded
	msg := "segment complete"
	if summary.failedAny() {
		phase = sdpv1alpha1.PipelineRunFailed
		msg = "segment failed"
	} else if paused {
		phase = sdpv1alpha1.PipelineRunRunning
		msg = "paused at approval gate"
	}
	return paused, cb.Send(sdpv1alpha1.MessageStatusUpdate, summary.statusFrame(p, phase, msg))
}

// runTargetTask creates one target-cluster Job from the shared JobBuilder,
// waits for its verdict, deletes it, and refluxes the task phase. A non-zero
// Job outcome is a task failure; hub orchestrator owns retries via ResumeFrom.
func runTargetTask(ctx context.Context, clientset kubernetes.Interface, builder *jobbuild.JobBuilder, p sdpv1alpha1.ApplyPipelineRunPayload, ns string, task sdpv1alpha1.PipelineTaskSpec, summary *runSummary, cb *CallbackClient) {
	job := builder.Build(syntheticTaskRun(p, ns, task))
	defer func() {
		_ = clientset.BatchV1().Jobs(ns).Delete(ctx, job.Name, metav1.DeleteOptions{})
	}()
	// A rerun segment reuses the deterministic name; clear the old Job first
	// so a completed predecessor cannot be mistaken for this attempt.
	if err := clientset.BatchV1().Jobs(ns).Delete(ctx, job.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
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
	if _, err := clientset.BatchV1().Jobs(ns).Create(ctx, job, metav1.CreateOptions{}); err != nil {
		summary.failIfPending(task.Name, fmt.Sprintf("create task job: %v", describeForbidden(err, ns, "jobs.batch", "create")))
		reportTaskFrame(p, summary, cb, task.Name)
		return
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
	defer cancel()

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

func reportTaskFrame(p sdpv1alpha1.ApplyPipelineRunPayload, summary *runSummary, cb *CallbackClient, task string) {
	phase := sdpv1alpha1.PipelineRunRunning
	if summary.failedAny() {
		phase = sdpv1alpha1.PipelineRunFailed
	}
	if err := cb.Send(sdpv1alpha1.MessageStatusUpdate, summary.statusFrame(p, phase, summary.messageFor(task))); err != nil {
		log.Printf("execmode: task status report for %q failed: %v", task, err)
	}
}

// syntheticTaskRun gives JobBuilder the same TaskRun shape the controller used
// to construct from a CR — without ever writing that CR to the target cluster.
func syntheticTaskRun(p sdpv1alpha1.ApplyPipelineRunPayload, ns string, task sdpv1alpha1.PipelineTaskSpec) *sdpv1alpha1.TaskRun {
	repo := task.Repo
	if repo == nil {
		repo = p.Spec.Repo
	}
	return &sdpv1alpha1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskJobName(p, task),
			Namespace: ns,
		},
		Spec: sdpv1alpha1.TaskRunSpec{
			PipelineRunRef:     p.Name,
			TaskName:           task.Name,
			Type:               task.Type,
			Image:              task.Image,
			ScriptPath:         task.ScriptPath,
			ScriptArgs:         task.ScriptArgs,
			Command:            task.Command,
			Args:               task.Args,
			Repo:               repo,
			Produces:           task.Produces,
			Consumes:           task.Consumes,
			Namespace:          ns,
			ServiceAccountName: p.Spec.ServiceAccountName,
			RetryPolicy:        task.RetryPolicy,
			TimeoutSeconds:     task.TimeoutSeconds,
			ReleaseSpec:        task.ReleaseSpec,
			// Canary is hub-owned in S3; the task Job runs the plain release.
			RolloutSpec: nil,
			Params:      p.Spec.Params,
			Privileged:  task.Privileged,
			HubRunID:    p.RunID,
			HubRunToken: p.RunToken,
		},
	}
}

// taskJobName derives the target-cluster Job name for one task. The segment
// suffix (first 8 chars of SDP_DISPATCH_JOB_ID) keeps a rerun's Job from
// colliding with the previous segment's Job of the same name while that one
// is still in graceful deletion; it is empty only when the env is absent
// (unit fixtures), which keeps the legacy bare form.
func taskJobName(p sdpv1alpha1.ApplyPipelineRunPayload, task sdpv1alpha1.PipelineTaskSpec) string {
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

// ensureTaskServiceAccount creates the ServiceAccount the task Jobs run as
// when it is missing. Without it the Job controller cannot create the task
// pod (FailedCreate) and the Job stays 0/1 forever — neither Succeeded nor
// Failed — so the absence is healed here instead of being left for the
// poll loop to wait out.
func ensureTaskServiceAccount(ctx context.Context, clientset kubernetes.Interface, ns, name string) error {
	_, err := clientset.CoreV1().ServiceAccounts(ns).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return describeForbidden(err, ns, "serviceaccounts", "get")
	}
	_, err = clientset.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
	}, metav1.CreateOptions{})
	return describeForbidden(err, ns, "serviceaccounts", "create")
}

// releaseRBACRules is what `helm upgrade --install` needs in the target
// namespace, expressed as the task ServiceAccount's point of view. It is
// deliberately the union helm touches for a plain chart (workloads, service
// discovery, config, storage, batch and ingress); a chart that uses CRDs
// needs more, and the administrator grants that out of band.
var releaseRBACRules = []struct {
	group    string
	resource string
}{
	{"", "secrets"},
	{"", "configmaps"},
	{"", "services"},
	{"", "serviceaccounts"},
	{"", "persistentvolumeclaims"},
	{"", "pods"},
	{"apps", "deployments"},
	{"apps", "statefulsets"},
	{"batch", "jobs"},
	{"networking.k8s.io", "ingresses"},
}

// preflightReleaseRBAC asks the target API server, via SubjectAccessReview,
// whether the task ServiceAccount may create and list the resources helm
// needs in every Release task's target namespace. The exec Job itself acts as
// the kubeconfig identity, so the review is issued by that identity on the
// ServiceAccount's behalf; if the identity may not create reviews at all the
// check is skipped rather than failing the launch — the kubeconfig's own
// access is a separate concern that the task Job will surface on its own.
// A denied rule fails the launch before any task Job exists, naming the
// grant the target cluster's administrator must make.
func preflightReleaseRBAC(ctx context.Context, clientset kubernetes.Interface, tasks []sdpv1alpha1.PipelineTaskSpec, sa, saNamespace string) error {
	targets := releaseTargetNamespaces(tasks, saNamespace)
	if len(targets) == 0 {
		return nil
	}
	subject := "system:serviceaccount:" + saNamespace + ":" + sa
	for _, ns := range targets {
		for _, rule := range releaseRBACRules {
			for _, verb := range []string{"create", "list"} {
				allowed, err := subjectAccessReview(ctx, clientset, subject, rule.group, rule.resource, verb, ns)
				if err != nil {
					log.Printf("execmode: release rbac preflight skipped (%s %s/%s in %q): %v", verb, rule.group, rule.resource, ns, err)
					return nil
				}
				if !allowed {
					return fmt.Errorf(
						"execmode: task service account %s lacks %s on %s/%s in namespace %q — helm cannot release there; grant it on the target cluster (the platform does not create Roles: the identity is the administrator's to decide)",
						subject, verb, rule.group, rule.resource, ns)
				}
			}
		}
	}
	return nil
}

// releaseTargetNamespaces lists the distinct namespaces Release tasks act
// in. A Release without TargetNamespace uses the segment namespace.
func releaseTargetNamespaces(tasks []sdpv1alpha1.PipelineTaskSpec, fallback string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range tasks {
		if t.Type != sdpv1alpha1.TaskTypeRelease {
			continue
		}
		ns := fallback
		if t.ReleaseSpec != nil && t.ReleaseSpec.TargetNamespace != "" {
			ns = t.ReleaseSpec.TargetNamespace
		}
		if !seen[ns] {
			seen[ns] = true
			out = append(out, ns)
		}
	}
	return out
}

// subjectAccessReview issues one SubjectAccessReview and reports whether the
// subject is allowed. Any API error (including Forbidden on the review
// itself) is returned so the caller can decide to skip the preflight.
func subjectAccessReview(ctx context.Context, clientset kubernetes.Interface, user, group, resource, verb, namespace string) (bool, error) {
	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: user,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:     group,
				Resource:  resource,
				Verb:      verb,
				Namespace: namespace,
			},
		},
	}
	res, err := clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return res.Status.Allowed, nil
}
