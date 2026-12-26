package service

import (
	"context"
	"fmt"
	"time"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
)

// DefaultRunTimeout is the run-level timeout applied to runs created with
// timeout_seconds = 0 (hub#105). 1h bounds the worst case for a pipeline whose
// container died mid-flight: without it such a run holds Running — and, since
// the EXEC_CONCURRENCY gate (hub#104), a real slot — until someone cancels it
// by hand.
const DefaultRunTimeout = time.Hour

// DefaultSweepInterval is the fixed period of the run housekeeping loop. It is
// not configurable: the loop only executes intent the user already expressed
// (run-level timeouts set via timeoutSeconds, queued runs waiting for a slot),
// so there is no "opt in" to withhold — a deployment that could switch it off
// would silently stop honouring those settings.
const DefaultSweepInterval = 60 * time.Second

// SweepRunTimeouts fails runs whose O-39 run-level timeout has elapsed. A run
// is "timed out" when COALESCE(start_time, created_at) + effective_timeout has
// passed and it is still non-terminal, where effective_timeout is
// timeout_seconds if > 0 and the service's run default otherwise (hub#105:
// zero means "use the default", never "never time out"). The terminal write
// mirrors ApplyStatus so the finished-hook / notify sink fire as for any other
// terminal transition. Failures are logged and swallowed — this is a
// housekeeping job; it must never take the hub down or retry-storm.
func (s *PipelineRunService) SweepRunTimeouts(ctx context.Context, now time.Time) (int, error) {
	def := s.runDefaultTimeout
	if def <= 0 {
		def = DefaultRunTimeout
	}
	runs, err := s.repo.FindTimedOut(now, def)
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range runs {
		run := runs[i]
		// The terminal write is a phase-guarded CAS: a run that reached a real
		// terminal phase (status reflux) between the FindTimedOut snapshot and
		// this write updates zero rows and is skipped — the reaper can never
		// overwrite a Succeeded outcome with a synthetic timeout failure, and
		// the failure notification only fires for runs it actually failed.
		run.Phase = runnerapi.PipelineRunFailed
		run.Message = "PipelineRunTimeout"
		run.CompletionTime = &now
		written := false
		if cas, ok := s.repo.(phaseCASStore); ok {
			rows, uerr := cas.TransitionPhase(run.ID, activeRunPhasesPlusQueued(),
				runnerapi.PipelineRunFailed, "PipelineRunTimeout", &now)
			if uerr != nil {
				applog.Warnf("run-timeout: mark failed failed id=%s err=%v", run.ID, uerr)
				continue
			}
			if rows == 0 {
				continue
			}
			written = true
		} else {
			if err := s.repo.Update(&run); err != nil {
				applog.Warnf("run-timeout: mark failed failed id=%s err=%v", run.ID, err)
				continue
			}
			written = true
		}
		if !written {
			continue
		}
		n++
		if s.finishedHook != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						applog.Warnf("run-timeout: finished hook panicked for run %s: %v", run.ID, r)
					}
				}()
				s.finishedHook(run.PipelineID, string(runnerapi.PipelineRunFailed))
			}()
		}
		if s.notifySink != nil && run.TriggeredBy != "" {
			func() {
				defer func() {
					if r := recover(); r != nil {
						applog.Warnf("run-timeout: notify sink panicked for run %s: %v", run.ID, r)
					}
				}()
				s.notifySink("run_failed", run.TriggeredBy,
					fmt.Sprintf("[SDP] 运行超时失败：%s", run.CRName),
					fmt.Sprintf("运行 %s 超过运行级超时阈值，已被自动终止。\n时间: %s",
						run.CRName, now.Format(time.RFC3339)))
			}()
		}
	}
	return n, nil
}

// RunBackground runs the periodic housekeeping loop for the run service at
// DefaultSweepInterval: O-39 run-level timeout sweeps and O-41 queued-run
// promotion. Call once per instance; it returns when ctx is cancelled.
func (s *PipelineRunService) RunBackground(ctx context.Context) {
	ticker := time.NewTicker(DefaultSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.gated() {
				continue // standby 实例静默跳过，接管后自动恢复
			}
			if _, err := s.SweepRunTimeouts(ctx, time.Now()); err != nil {
				applog.Warnf("run-timeout sweep: %v", err)
			}
			if err := s.SweepQueued(ctx); err != nil {
				applog.Warnf("queued-run sweep: %v", err)
			}
		}
	}
}
