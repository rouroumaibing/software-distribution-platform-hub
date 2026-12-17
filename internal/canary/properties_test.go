package canary

import (
	"math/rand"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runnerproto"
)

// Property tests with a deterministic generator; no external dependency.
// Ported from runner/pkg/canary to lock hub/runtime decision parity (S1).

func TestPauseStartRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(20261121))
	for i := 0; i < 600; i++ {
		idx := int32(r.Intn(1000))
		sec := int64(r.Intn(1_700_000_000))
		moment := time.Unix(sec, 0).UTC().Truncate(time.Second)
		s := FormatPauseStart(idx, moment)
		gotIdx, gotTime, ok := ParsePauseStart(s)
		if !ok {
			t.Fatalf("parse failed for %q", s)
		}
		if gotIdx != idx || !gotTime.Equal(moment) {
			t.Fatalf("round-trip mismatch: idx=%d/%d time=%v/%v", idx, gotIdx, moment, gotTime)
		}
	}
}

func TestWeightReplicasInvariants(t *testing.T) {
	r := rand.New(rand.NewSource(20261122))
	for i := 0; i < 600; i++ {
		total := int32(r.Intn(200))
		weight := int32(r.Intn(101))
		got := weightReplicas(weight, total)
		if got < 0 || got > total {
			t.Fatalf("weightReplicas(%d,%d)=%d out of [0,%d]", weight, total, got, total)
		}
		if weight == 0 && got != 0 {
			t.Fatalf("zero weight should yield 0, got %d", got)
		}
		if weight == 100 && got != total {
			t.Fatalf("weight=100 should yield total=%d, got %d", total, got)
		}
		if weight > 0 && weightReplicas(weight-1, total) > got {
			t.Fatalf("not monotonic at weight=%d total=%d", weight, total)
		}
	}
	if weightReplicas(50, 10) != 5 || weightReplicas(0, 10) != 0 || weightReplicas(100, 10) != 10 {
		t.Fatal("weightReplicas closed-form checkpoints failed")
	}
}

func TestTimedPauseStatusClockInvariants(t *testing.T) {
	r := rand.New(rand.NewSource(20261123))
	const duration = 30 * time.Second
	for i := 0; i < 600; i++ {
		idx := int32(r.Intn(5))
		elapsed := time.Duration(r.Intn(120)) * time.Second
		healthy := r.Intn(2) == 0

		s := mkState()
		s.Spec.Steps = []runnerapi.CanaryStep{
			{Pause: &runnerapi.PauseStep{Duration: &metav1.Duration{Duration: duration}}},
		}
		started := metav1.NewTime(time.Now().Add(-elapsed))
		s.Status.PauseStartTime = &started
		s.Status.PauseStepIndex = idx

		d := Evaluate(s, 0, 0, 4, healthy)
		wantAdvance := idx == s.Status.CurrentStepIndex && elapsed >= duration && healthy
		gotAdvance := d.CurrentStepIndex == 1 && d.Phase == runnerapi.RolloutProgressing
		if gotAdvance != wantAdvance {
			t.Fatalf("idx=%d elapsed=%v healthy=%v: advance=%v want %v",
				idx, elapsed, healthy, gotAdvance, wantAdvance)
		}
	}
}
