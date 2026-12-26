package executor

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func mustJob(name string) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "sdp-workflow", Name: name}}
}

// hub#113: DeleteJobAndSecret must treat a missing Job or Secret as
// already-cleaned. The Job carries a TTL-after-finished backstop and can be
// collected before the executor gets to it, while the task-scoped Secret has
// no owner reference and stays. Bailing on the Job's NotFound left the Secret
// behind, and the retry's CreateSecret then failed with AlreadyExists — a
// reclaimed row that could never actually relaunch.

func newFakeClientset() (*fake.Clientset, *inClusterClient) {
	cs := fake.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "sdp-workflow", Name: "sdp-exec-x"},
	})
	return cs, &inClusterClient{cs: cs}
}

func TestDeleteJobAndSecret_JobAlreadyGoneStillRemovesSecret(t *testing.T) {
	cs, c := newFakeClientset()
	// Only the Secret exists; the Job was collected.
	if err := c.DeleteJobAndSecret(context.Background(), "sdp-workflow", "sdp-exec-x"); err != nil {
		t.Fatalf("DeleteJobAndSecret: %v (Job NotFound must not abort Secret cleanup)", err)
	}
	_, err := cs.CoreV1().Secrets("sdp-workflow").Get(context.Background(), "sdp-exec-x", metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("secret still present after cleanup: err=%v", err)
	}
}

func TestDeleteJobAndSecret_NothingLeftIsNoop(t *testing.T) {
	_, c := newFakeClientset()
	// Neither exists: the pair was already cleaned by an earlier pass.
	if err := c.DeleteJobAndSecret(context.Background(), "sdp-workflow", "sdp-exec-none"); err != nil {
		t.Fatalf("DeleteJobAndSecret: %v (both NotFound must be a no-op)", err)
	}
}

func TestJobExists(t *testing.T) {
	cs, c := newFakeClientset()
	ctx := context.Background()
	if ok, err := c.JobExists(ctx, "sdp-workflow", "nope"); err != nil || ok {
		t.Fatalf("JobExists(missing) = %v,%v; want false,nil", ok, err)
	}
	// Create a Job through the fake clientset's batch API.
	// (buildJobFromTemplate needs the full template; use the raw API here.)
	// A Job is created via CreateJob below in driver tests; here just check
	// the "exists" branch by creating one directly.
	batch := cs.BatchV1().Jobs("sdp-workflow")
	if _, err := batch.Create(ctx, mustJob("sdp-exec-live"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("create job: %v", err)
	}
	if ok, err := c.JobExists(ctx, "sdp-workflow", "sdp-exec-live"); err != nil || !ok {
		t.Fatalf("JobExists(present) = %v,%v; want true,nil", ok, err)
	}
}
