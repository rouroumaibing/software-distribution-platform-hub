package jobbuild

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	sdpv1alpha1 "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1alpha1"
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
	tr := &sdpv1alpha1.TaskRun{Spec: sdpv1alpha1.TaskRunSpec{
		Type:        sdpv1alpha1.TaskTypeRelease,
		TaskName:    "apply",
		Namespace:   "shop",
		ReleaseSpec: &sdpv1alpha1.ReleaseSpec{Source: sdpv1alpha1.ReleaseSourceManifest},
	}}
	c := b.releaseContainer(tr)
	if v, ok := kubeconfigEnv(c); !ok || v == "" {
		t.Errorf("kubectl container must carry KUBECONFIG, got %q present=%v", v, ok)
	}
	if !hasKubeconfigMount(c) {
		t.Errorf("kubectl container must mount the kubeconfig volume read-only")
	}
}

// Build and Test tasks never talk to the target API; mounting the kubeconfig
// there would widen its exposure for nothing.
func TestNonReleaseJob_HasNoKubeconfig(t *testing.T) {
	b := NewJobBuilder()
	tr := &sdpv1alpha1.TaskRun{Spec: sdpv1alpha1.TaskRunSpec{
		Type:      sdpv1alpha1.TaskTypeBuild,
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
