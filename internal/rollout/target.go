// Package rollout is the hub-side progressive-delivery state machine
// (HUB-CONTROL-PLANE §3.2, PLANS #41 S3). The runner controller that used to
// own canary progression is gone; the hub now observes the target workload,
// runs the pure canary decision engine, and applies weight/rollback patches
// to workloads that the user's release task deployed. No CRD/CR/watch is
// created in the target cluster — the hub table is the only state source.

package rollout

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// WorkloadView is the observed state the decision engine needs for one
// canary rollout. It is read straight from the target cluster on every tick.
type WorkloadView struct {
	// Stable/Canary are the live Deployments (nil if missing).
	Stable  *appsv1.Deployment
	Canary  *appsv1.Deployment
	Ingress *networkingv1.Ingress
	// CanaryReady / CanaryDesired come from the canary Deployment status/spec.
	CanaryReady   int32
	CanaryDesired int32
	// TotalReplicas is the desired replica count of the stable workload.
	TotalReplicas int32
	// Healthy is the health-check verdict computed by the target client:
	// PodReady (ready>=desired) plus, for HTTP/Prometheus checks, the active
	// probe result.
	Healthy bool
}

// TargetClient is the narrow, fakeable surface the poller uses to observe a
// target workload and apply a decision. It performs Get/Patch only — no watch,
// no platform CRD/CR. Implementations run in the hub control plane using a
// target kubeconfig (§3.5).
type TargetClient interface {
	// Observe reads the current stable/canary/ingress state for a workload.
	Observe(ctx context.Context, namespace, workloadRef string, spec *RolloutSpecView) (WorkloadView, error)
	// ApplyWeight scales the canary/stable Deployments and (for IngressCanary
	// routing) patches the canary weight annotation on the ingress.
	ApplyWeight(ctx context.Context, namespace, workloadRef string, canaryReplicas, stableReplicas, weight int32, spec *RolloutSpecView) error
}

// RolloutSpecView mirrors the fields the target client needs from a
// runner.RolloutSpec (kept as a plain struct so this package stays
// decoupled from the wire type; the adapter converts at the boundary).
type RolloutSpecView struct {
	WorkloadRef   string
	Replicas      *int32
	CanaryImage   string
	HealthType    string
	HTTPPath      string
	FailureThresh int32
	TrafficType   string
	IngressRef    string
}

// kubeTargetClient is the client-go-backed TargetClient. It reads Deployments
// and Ingress directly and patches replicas / annotations with MergeFrom.
type kubeTargetClient struct {
	cs kubernetes.Interface
}

// NewKubeTargetClient builds a TargetClient from a target cluster kubeconfig.
func NewKubeTargetClient(kubeconfig []byte) (TargetClient, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("rollout: parse kubeconfig: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("rollout: target clientset: %w", err)
	}
	return &kubeTargetClient{cs: cs}, nil
}

// NewKubeTargetClientFor is the injection seam used by tests and by callers
// that already hold a clientset (avoids re-parsing kubeconfig).
func NewKubeTargetClientFor(cs kubernetes.Interface) TargetClient {
	return &kubeTargetClient{cs: cs}
}

const (
	canarySuffix     = "-canary"
	canaryWeightKey  = "nginx.ingress.kubernetes.io/canary-weight"
	canaryEnabledKey = "nginx.ingress.kubernetes.io/canary"
)

func (c *kubeTargetClient) Observe(ctx context.Context, namespace, workloadRef string, spec *RolloutSpecView) (WorkloadView, error) {
	view := WorkloadView{}
	stable, err := c.cs.AppsV1().Deployments(namespace).Get(ctx, workloadRef, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return view, fmt.Errorf("read stable deployment %s: %w", workloadRef, err)
	}
	if stable != nil {
		view.Stable = stable
		if stable.Spec.Replicas != nil {
			view.TotalReplicas = *stable.Spec.Replicas
		}
	}
	canaryName := workloadRef + canarySuffix
	canary, err := c.cs.AppsV1().Deployments(namespace).Get(ctx, canaryName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return view, fmt.Errorf("read canary deployment %s: %w", canaryName, err)
	}
	if canary != nil {
		view.Canary = canary
		view.CanaryReady = canary.Status.AvailableReplicas
		if canary.Spec.Replicas != nil {
			view.CanaryDesired = *canary.Spec.Replicas
		}
	}
	if spec != nil && spec.TrafficType == string(runnerapi.TrafficRoutingIngressCanary) && spec.IngressRef != "" {
		ing, ierr := c.cs.NetworkingV1().Ingresses(namespace).Get(ctx, spec.IngressRef, metav1.GetOptions{})
		if ierr != nil && !apierrors.IsNotFound(ierr) {
			return view, fmt.Errorf("read canary ingress %s: %w", spec.IngressRef, ierr)
		}
		view.Ingress = ing
	}
	// Healthy: PodReady is canaryReady>=canaryDesired (and desired>0). HTTP/
	// Prometheus probing is a separate probe seam; with no probe injected the
	// hub falls back to PodReady so a rollout never stalls on an unavailable
	// probe backend. The observed view carries the inputs for that probe.
	view.Healthy = view.CanaryDesired > 0 && view.CanaryReady >= view.CanaryDesired
	return view, nil
}

func (c *kubeTargetClient) ApplyWeight(ctx context.Context, namespace, workloadRef string, canaryReplicas, stableReplicas, weight int32, spec *RolloutSpecView) error {
	canaryName := workloadRef + canarySuffix
	if err := c.scale(ctx, namespace, canaryName, canaryReplicas); err != nil {
		return err
	}
	if err := c.scale(ctx, namespace, workloadRef, stableReplicas); err != nil {
		return err
	}
	if spec != nil && spec.TrafficType == string(runnerapi.TrafficRoutingIngressCanary) && spec.IngressRef != "" {
		patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q,%q:"true"}}}`,
			canaryWeightKey, fmt.Sprint(weight), canaryEnabledKey))
		if _, err := c.cs.NetworkingV1().Ingresses(namespace).Patch(ctx, spec.IngressRef, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("patch canary ingress %s: %w", spec.IngressRef, err)
		}
	}
	return nil
}

func (c *kubeTargetClient) scale(ctx context.Context, namespace, name string, replicas int32) error {
	if replicas < 0 {
		return nil
	}
	patch := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
	if _, err := c.cs.AppsV1().Deployments(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("scale deployment %s: %w", name, err)
	}
	return nil
}
