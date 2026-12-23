package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RolloutPhase represents the lifecycle phase of a Rollout.
type RolloutPhase string

const (
	RolloutProgressing RolloutPhase = "Progressing"
	RolloutPaused      RolloutPhase = "Paused"
	RolloutHealthy     RolloutPhase = "Healthy"
	RolloutDegraded    RolloutPhase = "Degraded"
	RolloutRollingBack RolloutPhase = "RollingBack"

	// Terminal states (decision #7, ui-12 §4.5): Failed stops a rollout whose
	// health checks are past threshold without auto-rollback; RolledBack marks
	// a completed revert to 0% canary weight. Both are end states — the
	// reconciler holds on them instead of resuming the step walk.
	RolloutFailed     RolloutPhase = "Failed"
	RolloutRolledBack RolloutPhase = "RolledBack"
)

// AllRolloutPhases lists every RolloutPhase in declaration order, for
// callers that need to iterate the enum (filters, validation) instead of
// hand-copying the constant list.
func AllRolloutPhases() []RolloutPhase {
	return []RolloutPhase{
		RolloutProgressing, RolloutPaused, RolloutHealthy, RolloutDegraded,
		RolloutRollingBack, RolloutFailed, RolloutRolledBack,
	}
}

// IsRolloutTerminal reports phases after which the step walk never resumes.
// Healthy / Degraded / Failed / RolledBack are end states; Progressing,
// Paused and RollingBack are not (RollingBack is the transition that still
// has to converge to RolledBack). This is the single definition of
// "finished" — completion_time stamping, the controller's stop set and the
// release-view filter all derive from it instead of re-listing phases.
func IsRolloutTerminal(p RolloutPhase) bool {
	switch p {
	case RolloutHealthy, RolloutDegraded, RolloutFailed, RolloutRolledBack:
		return true
	}
	return false
}

// RolloutSucceeded reports terminal phases that count as a successful
// release task: Healthy (all steps done) and RolledBack (a completed revert
// is a handled outcome, not a failure). Degraded and Failed map to failure.
func RolloutSucceeded(p RolloutPhase) bool {
	return p == RolloutHealthy || p == RolloutRolledBack
}

// TrafficRoutingType selects how canary traffic is split.
type TrafficRoutingType string

const (
	// TrafficRoutingDeploymentWeight splits traffic by adjusting the ratio
	// of stable vs. canary Pod replicas behind a single Service selector.
	TrafficRoutingDeploymentWeight TrafficRoutingType = "DeploymentWeight"
	// TrafficRoutingIngressCanary uses an Ingress controller's native
	// canary-weight annotation (e.g. ingress-nginx) for precise percentage
	// splits independent of replica count.
	TrafficRoutingIngressCanary TrafficRoutingType = "IngressCanary"
)

// CanaryStep is one step of a progressive rollout: shift weight, then
// optionally pause before the controller evaluates health and proceeds.
type CanaryStep struct {
	// SetWeight is the percentage of traffic (0-100) routed to the canary version.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	SetWeight *int32 `json:"setWeight,omitempty"`

	// Pause holds the rollout at the current weight. Omit both SetWeight
	// and Pause is invalid; a step must do at least one of the two.
	Pause *PauseStep `json:"pause,omitempty"`
}

// PauseStep defines how long to pause at a given step.
type PauseStep struct {
	// Duration to pause for; if omitted, pause is indefinite until resumed
	// externally (e.g. by an operator approving progression, relayed via
	// the hub patching Rollout.Spec or a resume annotation).
	Duration *metav1.Duration `json:"duration,omitempty"`
}

// HealthCheckType selects how the rollout controller judges canary health
// at each step before advancing to the next one.
type HealthCheckType string

const (
	HealthCheckPodReady        HealthCheckType = "PodReady"
	HealthCheckHTTPProbe       HealthCheckType = "HTTPProbe"
	HealthCheckPrometheusQuery HealthCheckType = "PrometheusQuery"
)

// HealthCheckSpec defines how canary health is evaluated at each step.
type HealthCheckSpec struct {
	// +kubebuilder:validation:Enum=PodReady;HTTPProbe;PrometheusQuery
	Type HealthCheckType `json:"type"`

	// IntervalSeconds between health evaluations.
	// +kubebuilder:default=30
	IntervalSeconds int64 `json:"intervalSeconds,omitempty"`

	// FailureThreshold is the number of consecutive failed checks before
	// the controller triggers a rollback (if AutoRollback is true).
	// +kubebuilder:default=3
	FailureThreshold int32 `json:"failureThreshold,omitempty"`

	// HTTPPath is used when Type == HTTPProbe, evaluated against the
	// canary Pods directly.
	HTTPPath string `json:"httpPath,omitempty"`

	// PrometheusQueryExpr / PrometheusThreshold are used when
	// Type == PrometheusQuery, e.g. checking canary error rate against a
	// configured ceiling.
	PrometheusQueryExpr string `json:"prometheusQueryExpr,omitempty"`
	PrometheusThreshold string `json:"prometheusThreshold,omitempty"`
}

// TrafficRoutingSpec defines how traffic is actually split between
// stable and canary versions of the workload.
type TrafficRoutingSpec struct {
	// +kubebuilder:validation:Enum=DeploymentWeight;IngressCanary
	Type TrafficRoutingType `json:"type"`

	// IngressRef is required when Type == IngressCanary.
	IngressRef string `json:"ingressRef,omitempty"`
}

// RolloutSpec defines the desired state of a Rollout.
// Created by the PipelineRun/TaskRun controller for Release tasks, or
// directly by an operator for a standalone progressive deployment.
type RolloutSpec struct {
	// WorkloadRef is the name of the Deployment being progressively updated.
	WorkloadRef string `json:"workloadRef"`

	// Replicas is the desired total replica count for the workload. When set
	// it overrides the runner's default (and any stable Deployment already
	// present inherits this count). When nil the runner reads the live
	// stable Deployment's spec.replicas; if that's also unset it falls back
	// to the historical default of 2 (B-06 — prefer the real replica count
	// over a hard-coded constant).
	Replicas *int32 `json:"replicas,omitempty"`

	StableImage string `json:"stableImage"`
	CanaryImage string `json:"canaryImage"`

	// Steps defines the full progressive delivery plan, evaluated in order.
	// +kubebuilder:validation:MinItems=1
	Steps []CanaryStep `json:"steps"`

	HealthCheck HealthCheckSpec `json:"healthCheck"`

	TrafficRouting TrafficRoutingSpec `json:"trafficRouting"`

	// AutoRollback, when true, automatically reverts to 0% canary weight
	// once HealthCheck.FailureThreshold consecutive checks fail.
	// +kubebuilder:default=true
	AutoRollback bool `json:"autoRollback,omitempty"`
}
