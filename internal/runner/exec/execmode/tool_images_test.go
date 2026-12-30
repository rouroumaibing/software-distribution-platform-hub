package execmode

import (
	"testing"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/jobbuild"
)

// All four tool images must resolve through the same chain
// (SDP_JOB_IMAGE_<TOOL> → SDP_EXEC_IMAGE → constant). The exec image carries
// git, curl, sh, helm and kubectl, so a hub deployed without a dedicated
// tool-image registry can still run checkout / consume init containers and
// Release tasks. Before this test git / curl skipped the SDP_EXEC_IMAGE step
// and fell straight to the harbor constant, which left init containers in
// ImagePullBackOff on a hub without harbor.
func TestToolImages_DefaultToExecImageSymmetrically(t *testing.T) {
	for _, k := range []string{"SDP_JOB_IMAGE_GIT", "SDP_JOB_IMAGE_ARTIFACT", "SDP_JOB_IMAGE_HELM", "SDP_JOB_IMAGE_KUBECTL"} {
		t.Setenv(k, "")
	}
	t.Setenv("SDP_EXEC_IMAGE", "runner:test")
	b := newTargetJobBuilder(nil)

	want := []struct{ name, got string }{
		{"GitImage", b.GitImage},
		{"ArtifactImage", b.ArtifactImage},
		{"HelmImage", b.HelmImage},
		{"KubectlImage", b.KubectlImage},
	}
	for _, w := range want {
		if w.got != "runner:test" {
			t.Errorf("%s = %q, want the exec image (SDP_EXEC_IMAGE)", w.name, w.got)
		}
	}
}

// A per-tool override still wins over the exec image.
func TestToolImages_PerToolOverrideWins(t *testing.T) {
	t.Setenv("SDP_EXEC_IMAGE", "runner:test")
	t.Setenv("SDP_JOB_IMAGE_GIT", "git:custom")
	b := newTargetJobBuilder(nil)
	if b.GitImage != "git:custom" {
		t.Errorf("GitImage = %q, want the per-tool override", b.GitImage)
	}
	if b.ArtifactImage != "runner:test" {
		t.Errorf("ArtifactImage = %q, want the exec image", b.ArtifactImage)
	}
}

// With no env at all the compile-time constants are the last resort.
func TestToolImages_FallBackToConstants(t *testing.T) {
	for _, k := range []string{"SDP_EXEC_IMAGE", "SDP_JOB_IMAGE_GIT", "SDP_JOB_IMAGE_ARTIFACT", "SDP_JOB_IMAGE_HELM", "SDP_JOB_IMAGE_KUBECTL"} {
		t.Setenv(k, "")
	}
	b := newTargetJobBuilder(nil)
	if b.GitImage != jobbuild.DefaultGitImage || b.ArtifactImage != jobbuild.DefaultArtifactImage ||
		b.HelmImage != jobbuild.DefaultHelmImage || b.KubectlImage != jobbuild.DefaultKubectlImage {
		t.Errorf("constants expected, got git=%q curl=%q helm=%q kubectl=%q", b.GitImage, b.ArtifactImage, b.HelmImage, b.KubectlImage)
	}
}
