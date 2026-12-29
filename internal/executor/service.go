package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	applog "github.com/rouroumaibing/software-distribution-platform-hub/internal/common/logger"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/metrics"
	runmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
)

// Config carries the executor's deployment-shaped settings.
type Config struct {
	Namespace    string // hub namespace the Jobs are created in
	Image        string // exec image (hub env EXEC_IMAGE / chart execImage); required
	CallbackBase string // https base URL containers reflux to
	Batch        int    // max rows scanned per round
	// Concurrency caps how many execution Jobs the cluster may have in flight
	// at once (dispatching + dispatched rows in dispatch_jobs). The count is
	// read from the table each round rather than kept in memory, so the gate
	// is cluster-wide across replicas and releases capacity on terminal
	// frames processed by any instance.
	Concurrency int
	ExecTimeout time.Duration // stale-dispatching cutoff for the reaper
	Tick        time.Duration // loop interval
}

// DispatchStore is the narrow persistence surface of the durable execution
// queue; exec rows are its only payload and carry no WS-delivery semantics.
type DispatchStore interface {
	ListPendingExec(limit int) ([]runmodels.DispatchJob, error)
	CountActiveExec() (int64, error)
	MarkDispatching(id uuid.UUID) (int64, error)
	MarkLaunched(id uuid.UUID, podRef string) error
	MarkFailed(id uuid.UUID, lastErr string, nextRetryAt time.Time) error
	MarkDead(id uuid.UUID, lastErr string) error
	ListStaleDispatching(cutoff time.Time) ([]runmodels.DispatchJob, error)
	// ListStaleDispatched returns dispatched rows untouched since cutoff:
	// candidates for the liveness probe. Dispatched is also the resting
	// state of a healthy long-running Job, so the reaper must confirm the
	// Job is gone before reclaiming (see ReapTimedOut).
	ListStaleDispatched(cutoff time.Time) ([]runmodels.DispatchJob, error)
	// TouchDispatched refreshes updated_at on a dispatched row whose Job is
	// still alive, so the next sweep does not re-probe it within one period.
	TouchDispatched(ctx context.Context, id uuid.UUID) error
}

// TokenMinter mints the one-shot callback credential for a single execution
// round; wiring binds it to the run service's runtoken issuance.
type TokenMinter func(ctx context.Context, job runmodels.DispatchJob) (string, error)

// CapacitySource supplies the effective in-flight limit. It is a narrow
// interface so this package never imports the settings store; main wires the
// platform_settings-backed implementation. A read error means "cannot tell
// right now" and the round is skipped, exactly like a failed active-count.
type CapacitySource interface {
	ExecCapacity() (int, error)
}

// Executor is the in-hub consumer of dispatch_jobs execution rows: it claims
// rows via CAS, launches one runner-image Job per row on the hub cluster and
// reclaims lost rounds. Multi-replica safety is two-layered (RUNNER-INHUB §7.4):
// the cluster gate admits only the primary cluster's instances, and the
// MarkDispatching CAS collapses same-cluster contention to a single winner.
type Executor struct {
	store    DispatchStore
	resolver ConnResolver
	driver   JobDriver
	mint     TokenMinter
	cfg      Config

	// gate is the coordination role check (nil = ungated, single cluster):
	// only the primary cluster's instances execute tasks.
	gate func() bool

	// capacity overrides cfg.Concurrency while non-nil: the limit is re-read
	// every round so an administrator's change takes effect without a
	// restart (hub#106). nil = the deploy-time env value is the limit.
	capacity CapacitySource

	// wake is a capacity-1 signal channel. The run service pokes it right
	// after a dispatch row becomes claimable (pending), so the claim loop
	// runs a round immediately instead of waiting for the next tick. The
	// ticker stays as the fallback for rows nobody signals: orphans left by
	// a hub restart, held rows released by the queued-run sweep, and failed
	// rows whose backoff has elapsed.
	wake chan struct{}
	// wakeOverflow records that a Wake() arrived while the channel was
	// already full. That signal was coalesced on the assumption one round
	// drains every claimable row — but the row the dropped signal belonged
	// to may still have been unwritten when the round listed pending rows
	// (Create runs before Wake on the enqueue path, yet a concurrent
	// request's Create can land after this round's SELECT). Re-arming at
	// the end of a round closes that window without a per-row query.
	wakeOverflow atomic.Bool
}

func NewExecutor(store DispatchStore, resolver ConnResolver, driver JobDriver, mint TokenMinter, cfg Config) *Executor {
	if cfg.Batch <= 0 {
		cfg.Batch = 25
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 8
	}
	if cfg.ExecTimeout <= 0 {
		cfg.ExecTimeout = 2 * time.Minute
	}
	if cfg.Tick <= 0 {
		cfg.Tick = 5 * time.Second
	}
	return &Executor{store: store, resolver: resolver, driver: driver, mint: mint, cfg: cfg, wake: make(chan struct{}, 1)}
}

// SetSweepGate installs the coordination role gate (same pattern as the run
// service background sweeps).
func (e *Executor) SetSweepGate(gate func() bool) { e.gate = gate }

// SetCapacitySource installs the dynamic in-flight limit source.
func (e *Executor) SetCapacitySource(src CapacitySource) { e.capacity = src }

func (e *Executor) gated() bool { return e.gate == nil || e.gate() }

// concurrencyLimit is the effective in-flight cap for this round: the
// dynamic source when wired, else the deploy-time value.
func (e *Executor) concurrencyLimit() (int, error) {
	if e.capacity == nil {
		return e.cfg.Concurrency, nil
	}
	n, err := e.capacity.ExecCapacity()
	if err != nil {
		return 0, fmt.Errorf("exec capacity: %w", err)
	}
	if n <= 0 {
		// A non-positive limit would park the executor forever; the source
		// is expected to validate, so treat this as a broken source.
		return 0, fmt.Errorf("exec capacity: non-positive limit %d", n)
	}
	return n, nil
}

// Wake asks the claim loop to run a round as soon as possible. It never
// blocks: the channel holds at most one pending signal, and a second call
// while one is still queued is a no-op (one round drains every claimable
// row up to Batch, so coalescing signals loses nothing). The enqueue path
// calls this with no lock held and must not be slowed down by the executor.
func (e *Executor) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
		// A signal is already queued; remember that one more arrived so the
		// round it triggers ends with a re-check (see wakeOverflow).
		e.wakeOverflow.Store(true)
	}
}

// rearmIfOverflow schedules one more round when Wake() signals were
// coalesced during the last one. Called at the end of every round.
func (e *Executor) rearmIfOverflow() {
	if e.wakeOverflow.CompareAndSwap(true, false) {
		e.Wake()
	}
}

// Run is the claim loop; call once per instance from the background wiring.
// A round runs on either a wake signal or a tick. Both paths share the same
// gated CAS claim, so a wake arriving on a standby instance is a no-op and a
// wake racing a tick collapses to one winner per row. Only the tick path
// reaps timed-out rows; reaping is not latency-sensitive.
func (e *Executor) Run(ctx context.Context) {
	ticker := time.NewTicker(e.cfg.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
			e.round(ctx)
		case <-ticker.C:
			e.round(ctx)
			if err := e.ReapTimedOut(ctx); err != nil {
				applog.Infof("executor: reap failed: %v", err)
			}
		}
	}
}

// round runs one claim pass; errors are logged, never fatal. A round that
// coalesced wake signals re-arms itself once so a row written after the
// round's SELECT is still claimed without waiting for the ticker.
func (e *Executor) round(ctx context.Context) {
	if _, err := e.RunExecutionRound(ctx); err != nil {
		applog.Infof("executor: execution round failed: %v", err)
	}
	e.rearmIfOverflow()
}

// RunExecutionRound claims pending execution rows and launches one Job per
// claimed row, bounded by the cluster-wide concurrency gate. Returns the
// number of Jobs launched this round.
//
// Capacity is computed as the effective concurrency limit minus the rows
// currently in flight (dispatching + dispatched). Both are re-read every
// round: the count from the table, the limit from the capacity source when
// one is wired (hub#106), so an administrator's change takes effect on the
// next round without a restart. Two replicas may each observe the same
// headroom and together overshoot by up to one Batch's worth of rows before
// the next round sees the new count; the overshoot is transient and bounded,
// and the alternative — a cluster lock around the claim pass — would
// serialize every round for a gate whose job is to keep the hub cluster from
// being flooded, not to be exact. Lowering the limit never kills a running
// Job: headroom simply goes non-positive until enough rows finish.
func (e *Executor) RunExecutionRound(ctx context.Context) (int, error) {
	if !e.gated() {
		return 0, nil // standby instance: silent skip, resumes on takeover
	}
	inflightLimit, err := e.concurrencyLimit()
	if err != nil {
		return 0, err
	}
	running, err := e.store.CountActiveExec()
	if err != nil {
		return 0, fmt.Errorf("count active exec: %w", err)
	}
	headroom := int64(inflightLimit) - running
	if headroom <= 0 {
		return 0, nil // at capacity: terminal frames will free slots
	}
	limit := int(headroom)
	if limit > e.cfg.Batch {
		limit = e.cfg.Batch
	}
	jobs, err := e.store.ListPendingExec(limit)
	if err != nil {
		return 0, fmt.Errorf("list pending exec: %w", err)
	}
	launched := 0
	for i := range jobs {
		job := jobs[i]
		n, err := e.store.MarkDispatching(job.ID)
		if err != nil {
			return launched, err
		}
		if n == 0 {
			continue // another instance won the CAS
		}
		if err := e.launch(ctx, job); err != nil {
			applog.Infof("executor: launch failed for job %s: %v", job.ID, err)
			continue
		}
		launched++
	}
	return launched, nil
}

// launch runs the post-CAS half of one round. Every outcome lands a terminal
// mark on the row: launched (dispatched + pod ref), failed (backoff) or dead
// (retries exhausted) — the row is never left in dispatching except by a hub
// crash, which the reaper owns.
func (e *Executor) launch(ctx context.Context, job runmodels.DispatchJob) error {
	token := ""
	if e.mint != nil {
		t, err := e.mint(ctx, job)
		if err != nil {
			return e.fail(job, fmt.Sprintf("mint callback token: %v", err))
		}
		token = t
	}
	conn, err := e.resolver.ResolveConn(ctx, job)
	if err != nil {
		return e.fail(job, fmt.Sprintf("resolve target connection: %v", err))
	}
	ref, err := e.driver.Launch(ctx, ExecutableJob{
		JobID:         job.ID,
		PipelineRunID: job.PipelineRunID,
		EnvironmentID: job.EnvironmentID,
		ExecKind:      job.ExecKind,
		Payload:       json.RawMessage(job.Payload),
		CallbackBase:  e.cfg.CallbackBase,
		Token:         token,
		Image:         e.cfg.Image,
		Conn:          conn,
	})
	if err != nil {
		return e.fail(job, err.Error())
	}
	if err := e.store.MarkLaunched(job.ID, ref.String()); err != nil {
		// The Job IS running: do not retry-launch. Terminate it so the run
		// re-enters pending honestly instead of double-executing.
		_ = e.driver.Terminate(ctx, ref)
		return fmt.Errorf("mark launched (job %s terminated): %w", job.ID, err)
	}
	applog.Infof("executor: launched job %s (run %s, kind %s) as %s", job.ID, job.PipelineRunID, job.ExecKind, ref)
	return nil
}

// fail marks a launch failure with backoff, retiring the row as dead once
// its attempt budget is spent.
func (e *Executor) fail(job runmodels.DispatchJob, cause string) error {
	metrics.IncExec(metrics.ExecLaunchFailures)
	if job.Attempts >= maxExecAttempts {
		err := e.store.MarkDead(job.ID, cause)
		if err != nil {
			return err
		}
		return fmt.Errorf("job %s retired as dead: %s", job.ID, cause)
	}
	next := time.Now().Add(execBackoff(job.Attempts))
	err := e.store.MarkFailed(job.ID, cause, next)
	if err != nil {
		return err
	}
	return fmt.Errorf("job %s scheduled for retry: %s", job.ID, cause)
}

// maxExecAttempts mirrors the delivery retry budget (run service
// MaxDispatchAttempts): ten honest attempts before a row retires as dead.
const maxExecAttempts = 10

// execBackoff grows exponentially from 5s, capped at 2m.
func execBackoff(attempts int) time.Duration {
	backoff := 5 * time.Second
	for i := 0; i < attempts && backoff < 2*time.Minute; i++ {
		backoff *= 2
	}
	if backoff > 2*time.Minute {
		backoff = 2 * time.Minute
	}
	return backoff
}

// ReapTimedOut reclaims execution rounds lost to a hub crash or an API
// server outage: rows stuck in dispatching past the cutoff are rounds whose
// launch path (two API calls) never completed, so the orphan Job (pod ref
// present) is deleted and the row re-enters the failed→retry cycle. The
// runner-side apply is idempotent, so a round that in fact landed and is
// relaunched collapses to a no-op.
func (e *Executor) ReapTimedOut(ctx context.Context) error {
	if !e.gated() {
		return nil
	}
	stuck, err := e.store.ListStaleDispatching(time.Now().Add(-e.cfg.ExecTimeout))
	if err != nil {
		return fmt.Errorf("list stale dispatching: %w", err)
	}
	reclaimed := false
	for i := range stuck {
		job := stuck[i]
		if job.ExecPodRef != "" {
			ns, name := splitPodRef(job.ExecPodRef)
			if err := e.driver.Terminate(ctx, PodRef{Namespace: ns, Name: name}); err != nil {
				applog.Infof("executor: reap terminate %s failed: %v", job.ExecPodRef, err)
			}
		}
		next := time.Now().Add(execBackoff(job.Attempts))
		if err := e.store.MarkFailed(job.ID, "execution round lost before confirmation (hub restart or Job timeout)", next); err != nil {
			applog.Infof("executor: reap mark-failed %s failed: %v", job.ID, err)
		} else {
			metrics.IncExec(metrics.ExecReapedStale)
			applog.Infof("executor: reaped stale dispatching job %s (run %s)", job.ID, job.PipelineRunID)
			reclaimed = true
		}
	}
	// A reclaimed round frees a concurrency slot (EXEC_CONCURRENCY). Wake the
	// claim loop so a queued row can take it now instead of waiting for the
	// next tick; Wake is non-blocking and coalesces, so calling it per reap
	// costs nothing extra.
	if reclaimed {
		e.Wake()
	}
	return e.reapOrphanedDispatched(ctx)
}

// reapOrphanedDispatched closes the hub#113 gap: a dispatched row whose
// exec Job died without sending its segment-done frame (pod evicted,
// OOM-killed, node drained, Job deleted by hand) parks in dispatched
// forever — the callback never arrives, ReapTimedOut above only scans
// dispatching, and the row keeps holding a concurrency slot. The row's
// Job is the liveness signal: if the Job is gone the round is dead and
// the row re-enters the failed→retry cycle; if the Job is still there the
// row is a long-running task and is merely touched so it is not re-probed
// every tick. A lookup error leaves the row alone (an API outage must not
// reap live rows) and is retried on the next sweep.
func (e *Executor) reapOrphanedDispatched(ctx context.Context) error {
	stale, err := e.store.ListStaleDispatched(time.Now().Add(-e.cfg.ExecTimeout))
	if err != nil {
		return fmt.Errorf("list stale dispatched: %w", err)
	}
	reclaimed := false
	for i := range stale {
		job := stale[i]
		ns, name := splitPodRef(job.ExecPodRef)
		alive, aerr := e.driver.Exists(ctx, PodRef{Namespace: ns, Name: name})
		if aerr != nil {
			// Cannot tell: do not touch the row, probe again next sweep.
			applog.Infof("executor: liveness probe for dispatched job %s failed: %v", job.ID, aerr)
			continue
		}
		if alive {
			if terr := e.store.TouchDispatched(ctx, job.ID); terr != nil {
				applog.Infof("executor: touch dispatched job %s failed: %v", job.ID, terr)
			}
			continue
		}
		// The Job is gone but its task-scoped Secret may not be: the Secret
		// has no owner reference, so Job GC (TTL after finished) leaves it
		// behind and the retry's CreateSecret would fail with AlreadyExists.
		// Terminate treats a missing Job as already-cleaned and still removes
		// the Secret.
		if terr := e.driver.Terminate(ctx, PodRef{Namespace: ns, Name: name}); terr != nil {
			applog.Infof("executor: reap terminate leftover secret for %s failed: %v", job.ExecPodRef, terr)
		}
		next := time.Now().Add(execBackoff(job.Attempts))
		if err := e.store.MarkFailed(job.ID, "execution Job vanished before reporting done (evicted, OOM-killed or deleted)", next); err != nil {
			applog.Infof("executor: reap orphaned dispatched job %s failed: %v", job.ID, err)
			continue
		}
		metrics.IncExec(metrics.ExecReapedStale)
		applog.Infof("executor: reaped orphaned dispatched job %s (run %s, pod %s gone)", job.ID, job.PipelineRunID, job.ExecPodRef)
		reclaimed = true
	}
	if reclaimed {
		e.Wake()
	}
	return nil
}

// CleanupByRun deletes the execution Job of a run that reached a terminal
// phase (terminal-callback cleanup, RUNNER-INHUB §6 资源闭环). Missing
// resources are treated as already-cleaned.
func (e *Executor) CleanupByRun(ctx context.Context, store RunJobLookup, pipelineRunID uuid.UUID) error {
	job, err := store.LatestByRun(pipelineRunID)
	if err != nil {
		return err
	}
	if job.ExecPodRef == "" {
		return nil
	}
	ns, name := splitPodRef(job.ExecPodRef)
	if err := e.driver.Terminate(ctx, PodRef{Namespace: ns, Name: name}); err != nil {
		return err
	}
	return nil
}

// RunJobLookup is the read side CleanupByRun needs.
type RunJobLookup interface {
	LatestByRun(pipelineRunID uuid.UUID) (*runmodels.DispatchJob, error)
}

// SegmentStore is the persistence surface needed to retire a finished segment.
type SegmentStore interface {
	GetByID(id uuid.UUID) (*runmodels.DispatchJob, error)
	MarkCompletedIfActive(id uuid.UUID) (int64, error)
}

// CompleteSegment retires a finished segment row and deletes its base-cluster
// Job/Secret. The returned bool is the cross-replica CAS verdict: only the
// caller that won the segment state transition may advance the orchestrator
// or delete the base Job. The reaper remains the cleanup backstop.
func (e *Executor) CompleteSegment(ctx context.Context, store SegmentStore, jobID uuid.UUID) (bool, error) {
	job, err := store.GetByID(jobID)
	if err != nil {
		return false, fmt.Errorf("segment lookup %s: %w", jobID, err)
	}
	n, err := store.MarkCompletedIfActive(jobID)
	if err != nil {
		return false, fmt.Errorf("segment retire %s: %w", jobID, err)
	}
	if n == 0 {
		return false, nil // another replica already retired this segment
	}
	if job.ExecPodRef != "" {
		ns, name := splitPodRef(job.ExecPodRef)
		if err := e.driver.Terminate(ctx, PodRef{Namespace: ns, Name: name}); err != nil {
			applog.Infof("executor: segment cleanup %s failed: %v", job.ExecPodRef, err)
		}
	}
	return true, nil
}

func splitPodRef(ref string) (namespace, name string) {
	for i := 0; i < len(ref); i++ {
		if ref[i] == '/' {
			return ref[:i], ref[i+1:]
		}
	}
	return "", ref
}
