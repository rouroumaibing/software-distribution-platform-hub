package service

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	targetmodels "github.com/rouroumaibing/software-distribution-platform-hub/internal/target/models"
)

// fakeDispatchStore is an in-memory DispatchJobStore for offline unit tests.
type fakeDispatchStore struct {
	mu    sync.Mutex
	jobs  map[uuid.UUID]*models.DispatchJob
	order []uuid.UUID
}

func newFakeDispatchStore() *fakeDispatchStore {
	return &fakeDispatchStore{jobs: map[uuid.UUID]*models.DispatchJob{}}
}

func (s *fakeDispatchStore) Create(j *models.DispatchJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.ID == uuid.Nil {
		j.ID = uuid.New()
	}
	cp := *j
	s.jobs[cp.ID] = &cp
	s.order = append(s.order, cp.ID)
	return nil
}

func (s *fakeDispatchStore) GetByID(id uuid.UUID) (*models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *j
	return &cp, nil
}

func (s *fakeDispatchStore) MarkDispatching(id uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return 0, gorm.ErrRecordNotFound
	}
	if j.State != models.DispatchJobPending && j.State != models.DispatchJobFailed {
		return 0, nil
	}
	j.State = models.DispatchJobDispatching
	j.Attempts++
	return 1, nil
}

func (s *fakeDispatchStore) MarkDispatched(id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	j.State = models.DispatchJobDispatched
	j.LastError = ""
	j.NextRetryAt = nil
	return nil
}

func (s *fakeDispatchStore) MarkFailed(id uuid.UUID, lastErr string, next time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	j.State = models.DispatchJobFailed
	j.LastError = lastErr
	j.NextRetryAt = &next
	return nil
}

func (s *fakeDispatchStore) MarkDead(id uuid.UUID, lastErr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	j.State = models.DispatchJobDead
	j.LastError = lastErr
	j.NextRetryAt = nil
	return nil
}

func (s *fakeDispatchStore) MarkCompleted(id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil {
		j.State = models.DispatchJobCompleted
		j.NextRetryAt = nil
	}
	return nil
}

func (s *fakeDispatchStore) ListActiveApplyByRun(pipelineRunID uuid.UUID) ([]models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.DispatchJob
	active := map[models.DispatchJobState]bool{
		models.DispatchJobPending:     true,
		models.DispatchJobHeld:        true,
		models.DispatchJobDispatching: true,
		models.DispatchJobDispatched:  true,
	}
	for _, id := range s.order {
		j := s.jobs[id]
		if j.PipelineRunID == pipelineRunID && j.Kind == models.DispatchKindApply && active[j.State] {
			out = append(out, *j)
		}
	}
	return out, nil
}

func (s *fakeDispatchStore) ListStaleDispatching(cutoff time.Time) ([]models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.DispatchJob
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State == models.DispatchJobDispatching && j.UpdatedAt.Before(cutoff) {
			out = append(out, *j)
		}
	}
	return out, nil
}

// LatestByRun returns the last job inserted for a run (insertion order == created
// order in the fake). Satisfies DispatchJobStore for Redispatch tests.
func (s *fakeDispatchStore) LatestByRun(pipelineRunID uuid.UUID) (*models.DispatchJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found *models.DispatchJob
	for _, id := range s.order {
		j := s.jobs[id]
		if j.PipelineRunID == pipelineRunID {
			cp := *j
			found = &cp
		}
	}
	if found == nil {
		return nil, gorm.ErrRecordNotFound
	}
	return found, nil
}

// ReleaseHeld flips a held (O-41 queued) job back to pending; returns rows
// affected (0 when the job is not in held state).
func (s *fakeDispatchStore) ReleaseHeld(pipelineRunID uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, id := range s.order {
		j := s.jobs[id]
		if j.PipelineRunID == pipelineRunID && j.State == models.DispatchJobHeld {
			j.State = models.DispatchJobPending
			n++
		}
	}
	return n, nil
}

func (s *fakeDispatchStore) all() []models.DispatchJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]models.DispatchJob, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, *s.jobs[id])
	}
	return out
}

func (s *fakeDispatchStore) mustGet(t *testing.T, id uuid.UUID) *models.DispatchJob {
	t.Helper()
	j, err := s.GetByID(id)
	if err != nil {
		t.Fatalf("GetByID(%s): %v", id, err)
	}
	return j
}

func newTestService(store DispatchJobStore) *PipelineRunService {
	return &PipelineRunService{
		dispatchRepo: store,
		targetSvc:    fakeTargetStore{status: targetmodels.TargetStatusOnline},
	}
}

func samplePayload() *runnerapi.ApplyPipelineRunPayload {
	return &runnerapi.ApplyPipelineRunPayload{
		Name:      "pr-x",
		Namespace: "default",
		Spec:      runnerapi.PipelineRunSpec{PipelineRef: "p"},
	}
}

func mustMarshal(t *testing.T, v any) datatypes.JSON {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return datatypes.JSON(b)
}

func timePtr(t time.Time) *time.Time { return &t }

// TestEnqueueDispatchPersistsPendingExecRow: enqueueDispatch persists one
// pending exec row carrying the payload; nothing is pushed at enqueue time.
func TestEnqueueDispatchPersistsPendingExecRow(t *testing.T) {
	store := newFakeDispatchStore()
	svc := newTestService(store)

	runID, targetID := uuid.New(), uuid.New()
	run := &models.PipelineRun{ID: runID, Phase: runnerapi.PipelineRunPending}

	// Mirror of Trigger's tail: only a persistence error is fatal.
	err := svc.enqueueDispatch(run.ID, targetID, samplePayload())
	if err != nil {
		run.Phase = runnerapi.PipelineRunFailed
	}

	if err != nil {
		t.Fatalf("offline enqueue must not error: %v", err)
	}
	if run.Phase != runnerapi.PipelineRunPending {
		t.Fatalf("run must stay Pending when Runner offline, got %s", run.Phase)
	}
	jobs := store.all()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 dispatch job, got %d", len(jobs))
	}
	if jobs[0].State != models.DispatchJobPending {
		t.Fatalf("job must stay pending until the executor claims it, got %s", jobs[0].State)
	}
	if jobs[0].ExecKind != models.ExecKindKubernetes {
		t.Fatalf("exec kind = %q, want kubernetes", jobs[0].ExecKind)
	}
}
