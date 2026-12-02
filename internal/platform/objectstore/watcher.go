package objectstore

import (
	"context"
	"time"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
)

// Watch polls platform_settings so every hub replica converges after an admin
// switch. Polling (instead of a pub/sub channel) keeps the change mechanism in
// the same PG that already owns the setting, with no extra infrastructure.
// lastRevision is the revision applied locally at start-up; pass "" to force
// the first tick to apply whatever is stored.
func Watch(ctx context.Context, store Store, h *Handler, interval time.Duration, lastRevision string) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s, found, err := Load(store)
				if err != nil {
					applog.Warnf("objectstore: watch load failed: %v", err)
					continue
				}
				if !found || s.Revision == lastRevision {
					continue
				}
				if err := h.Activate(ctx, s); err != nil {
					applog.Warnf("objectstore: watch activate revision=%s failed: %v", s.Revision, err)
					continue
				}
				lastRevision = s.Revision
				applog.Infof("objectstore: activated stored profile=%s revision=%s", s.Profile, s.Revision)
			}
		}
	}()
}
