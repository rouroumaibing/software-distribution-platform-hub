package service

// RunTargetLiveness / FlipStaleOffline 单测：收敛器只翻「online 且心跳超窗」
// 的 target；无心跳（kubeconfig / ssh）与已 offline 的不动。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

type fakeLivenessStore struct {
	targets []models.Target
	updated []string
	listErr error
}

func (f *fakeLivenessStore) ListWhere(where string, args ...any) ([]models.Target, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	// Simulate the real WHERE semantics (status = ? AND last_heartbeat_at < ?)
	// so the sweep logic is exercised against a faithful filter.
	status, _ := args[0].(string)
	cutoff, _ := args[1].(time.Time)
	var out []models.Target
	for _, tg := range f.targets {
		if tg.Status == status && tg.LastHeartbeatAt != nil && tg.LastHeartbeatAt.Before(cutoff) {
			out = append(out, tg)
		}
	}
	return out, nil
}

func (f *fakeLivenessStore) Update(tg *models.Target) error {
	f.updated = append(f.updated, tg.Name)
	return nil
}

func TestFlipStaleOfflineFlipsOnlyStaleOnline(t *testing.T) {
	store := &fakeLivenessStore{targets: []models.Target{
		{Name: "dead-runner", Status: models.TargetStatusOnline,
			LastHeartbeatAt: ptr(time.Now().Add(-2 * time.Hour))},
		{Name: "local-dev", Status: models.TargetStatusOnline,
			LastHeartbeatAt: ptr(time.Now().Add(-5 * time.Second))},
		{Name: "ssh-box", Status: models.TargetStatusOnline, LastHeartbeatAt: nil},
		{Name: "already-off", Status: models.TargetStatusOffline,
			LastHeartbeatAt: ptr(time.Now().Add(-2 * time.Hour))},
	}}
	flipped, err := FlipStaleOffline(store, 60*time.Second)
	if err != nil {
		t.Fatalf("FlipStaleOffline: %v", err)
	}
	if len(flipped) != 1 || flipped[0] != "dead-runner" {
		t.Fatalf("expected only dead-runner flipped, got %v", flipped)
	}
}

func TestFlipStaleOfflineListErrorPropagates(t *testing.T) {
	store := &fakeLivenessStore{listErr: errors.New("db down")}
	if _, err := FlipStaleOffline(store, 60*time.Second); err == nil {
		t.Fatal("expected list error to propagate")
	}
}

func TestRunTargetLivenessStopsOnCtxCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunTargetLiveness(ctx, &fakeLivenessStore{}, time.Hour, 60*time.Second)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunTargetLiveness did not exit on ctx cancel")
	}
}

func ptr(t time.Time) *time.Time { return &t }
