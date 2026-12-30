package jobbuild

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	sdpv1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

func kubeconfigEnv(c corev1.Container) (string, bool) {
	for _, e := range c.Env {
		if e.Name == "KUBECONFIG" {
			return e.Value, true
		}
	}
	return "", false
}

func hasKubeconfigMount(c corev1.Container) bool {
	for _, m := range c.VolumeMounts {
		if m.Name == kubeconfigVolumeName {
			return m.ReadOnly && m.MountPath == kubeconfigMountPath
		}
	}
	return false
}

// helm and kubectl inside a Release task Job must act with the kubeconfig
// identity: the container reads the Secret through KUBECONFIG, mounted
// read-only. No ServiceAccount is injected anywhere into the Job.
func TestReleaseJob_MountsKubeconfigAndSetsNoServiceAccount(t *testing.T) {
	b := NewJobBuilder()
	tr := chartReleaseTask(nil, nil)
	tr.Spec.Namespace = "shop"
	job := b.Build(tr)

	if job.Spec.Template.Spec.ServiceAccountName != "" {
		t.Fatalf("task Job must not pin a ServiceAccount, got %q", job.Spec.Template.Spec.ServiceAccountName)
	}
	var vol *corev1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == kubeconfigVolumeName {
			vol = &job.Spec.Template.Spec.Volumes[i]
		}
	}
	if vol == nil || vol.Secret == nil {
		t.Fatalf("Release Job must mount the kubeconfig Secret volume, volumes=%+v", job.Spec.Template.Spec.Volumes)
	}
	if want := KubeconfigSecretName(job.Name); vol.Secret.SecretName != want {
		t.Fatalf("secret name = %q, want %q (derived from Job name)", vol.Secret.SecretName, want)
	}

	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name != "release" {
			continue
		}
		v, ok := kubeconfigEnv(c)
		if !ok || v != kubeconfigMountPath+"/"+kubeconfigFileName {
			t.Errorf("release container KUBECONFIG = %q present=%v", v, ok)
		}
		if !hasKubeconfigMount(c) {
			t.Errorf("release container must mount %s read-only at %s", kubeconfigVolumeName, kubeconfigMountPath)
		}
		return
	}
	t.Fatal("release container not found")
}

// The manifest branch runs kubectl; it needs the same kubeconfig mount.
func TestReleaseJob_ManifestBranchMountsKubeconfig(t *testing.T) {
	b := NewJobBuilder()
	tr := &sdpv1.TaskRun{Spec: sdpv1.TaskRunSpec{
		Type:        sdpv1.TaskTypeRelease,
		TaskName:    "apply",
		Namespace:   "shop",
		ReleaseSpec: &sdpv1.ReleaseSpec{Source: sdpv1.ReleaseSourceManifest},
	}}
	c := b.releaseContainer(tr)
	if v, ok := kubeconfigEnv(c); !ok || v == "" {
		t.Errorf("kubectl container must carry KUBECONFIG, got %q present=%v", v, ok)
	}
	if !hasKubeconfigMount(c) {
		t.Errorf("kubectl container must mount the kubeconfig volume read-only")
	}
}

// A Release task with a canary sub-spec goes through mainContainer (the
// user's deploy command creates the stable/canary workloads the hub poller
// then observes). That command is kubectl/helm against the target cluster,
// so the main container needs the same kubeconfig mount as releaseContainer.
func TestCanaryReleaseJob_MainContainerMountsKubeconfig(t *testing.T) {
	b := NewJobBuilder()
	tr := &sdpv1.TaskRun{Spec: sdpv1.TaskRunSpec{
		Type:        sdpv1.TaskTypeRelease,
		TaskName:    "canary-deploy",
		Namespace:   "shop",
		Image:       "kubectl:1.30",
		Command:     []string{"sh", "-c"},
		Args:        []string{"kubectl apply -f -"},
		ReleaseSpec: &sdpv1.ReleaseSpec{Source: sdpv1.ReleaseSourceManifest},
		RolloutSpec: &sdpv1.RolloutSpec{WorkloadRef: "web", Steps: []sdpv1.CanaryStep{{SetWeight: int32p(20)}}},
	}}
	job := b.Build(tr)

	var vol *corev1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == kubeconfigVolumeName {
			vol = &job.Spec.Template.Spec.Volumes[i]
		}
	}
	if vol == nil || vol.Secret == nil {
		t.Fatalf("canary Release Job must mount the kubeconfig Secret volume, volumes=%+v", job.Spec.Template.Spec.Volumes)
	}
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name != "main" {
			continue
		}
		if v, ok := kubeconfigEnv(c); !ok || v != kubeconfigMountPath+"/"+kubeconfigFileName {
			t.Errorf("main container KUBECONFIG = %q present=%v", v, ok)
		}
		if !hasKubeconfigMount(c) {
			t.Errorf("main container must mount %s read-only at %s", kubeconfigVolumeName, kubeconfigMountPath)
		}
		return
	}
	t.Fatal("main container not found")
}

func int32p(v int32) *int32 { return &v }

// Build and Test tasks never talk to the target API; mounting the kubeconfig
// there would widen its exposure for nothing.
func TestNonReleaseJob_HasNoKubeconfig(t *testing.T) {
	b := NewJobBuilder()
	tr := &sdpv1.TaskRun{Spec: sdpv1.TaskRunSpec{
		Type:      sdpv1.TaskTypeBuild,
		TaskName:  "build",
		Namespace: "shop",
		Image:     "golang:1.27",
	}}
	job := b.Build(tr)
	for _, v := range job.Spec.Template.Spec.Volumes {
		if v.Name == kubeconfigVolumeName {
			t.Fatalf("Build Job must not mount the kubeconfig volume")
		}
	}
	for _, c := range job.Spec.Template.Spec.Containers {
		if _, ok := kubeconfigEnv(c); ok {
			t.Errorf("container %s must not carry KUBECONFIG", c.Name)
		}
	}
}
