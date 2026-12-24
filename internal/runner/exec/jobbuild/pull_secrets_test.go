package jobbuild

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// Task images from a private registry need pod-scoped pull credentials on
// the target cluster. The field must land on the task Job pod spec (not the
// exec Job), and an empty value must not render an empty-named Secret.
func TestBuild_AttachesTaskImagePullSecrets(t *testing.T) {
	b := NewJobBuilder()
	b.TaskImagePullSecrets = []corev1.LocalObjectReference{{Name: "default-secret"}}
	job := b.Build(chartReleaseTask(nil, nil))

	got := job.Spec.Template.Spec.ImagePullSecrets
	if len(got) != 1 || got[0].Name != "default-secret" {
		t.Fatalf("task Job imagePullSecrets = %+v, want [default-secret]", got)
	}

	empty := NewJobBuilder().Build(chartReleaseTask(nil, nil))
	if len(empty.Spec.Template.Spec.ImagePullSecrets) != 0 {
		t.Fatalf("unset TaskImagePullSecrets must render none, got %+v", empty.Spec.Template.Spec.ImagePullSecrets)
	}
}
