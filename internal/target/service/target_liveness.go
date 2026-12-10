package service

// Target liveness convergence: a background sweep that flips online targets
// with a stale heartbeat to offline. The gateway already flips status on any
// clean WS disconnect (Heartbeat(id, false) in the connection teardown path),
// so this loop only covers the failure modes a clean disconnect cannot see —
// a half-open TCP connection, a runner pod crash, a network partition —
// where nobody calls Heartbeat and status would drift from reality forever.
//
// It mirrors the k8s node-lifecycle-controller pattern: the heartbeat
// timestamp is the authority, status is a derived view, and a periodic
// controller converges the view. selectTarget additionally refuses stale
// heartbeats at dispatch time (defense in depth), so a drift window cannot
// route work to a dead runner even before this sweep catches up.

import (
	"context"
	"time"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// TargetLivenessStore is the slice of the target repository the liveness
// sweep needs. Declared as an interface so tests can substitute a fake
// without a live Postgres.
type TargetLivenessStore interface {
	ListWhere(where string, args ...any) ([]models.Target, error)
	Update(tg *models.Target) error
}

// RunTargetLiveness flips stale online targets offline every interval until
// ctx is cancelled. staleAfter is how old a heartbeat may get before an
// online target is considered dead; a safe value is a few multiples of the
// runner's heartbeat tick (15s) — e.g. 60s tolerates 4 missed beats.
// Targets without any heartbeat (non-agent targets: kubeconfig / ssh have no
// WS connection) are never touched — their online status is operator-managed.
func RunTargetLiveness(ctx context.Context, store TargetLivenessStore, interval, staleAfter time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := FlipStaleOffline(store, staleAfter); err != nil {
				applog.Infof("target: liveness sweep failed: %v", err)
			}
		}
	}
}

// FlipStaleOffline is one convergence round: every target that is online but
// whose last heartbeat is older than staleAfter is flipped offline. Returns
// the names it flipped so callers can log the outcome.
func FlipStaleOffline(store TargetLivenessStore, staleAfter time.Duration) ([]string, error) {
	cutoff := time.Now().Add(-staleAfter)
	stale, err := store.ListWhere(
		"status = ? AND last_heartbeat_at IS NOT NULL AND last_heartbeat_at < ?",
		models.TargetStatusOnline, cutoff)
	if err != nil {
		return nil, err
	}
	var flipped []string
	for i := range stale {
		tg := &stale[i]
		tg.Status = models.TargetStatusOffline
		if err := store.Update(tg); err != nil {
			applog.Infof("target: flip stale target %s offline failed: %v", tg.Name, err)
			continue
		}
		flipped = append(flipped, tg.Name)
	}
	if len(flipped) > 0 {
		applog.Infof("target: flipped %d stale target(s) offline (heartbeat older than %s): %v",
			len(flipped), staleAfter, flipped)
	}
	return flipped, nil
}
