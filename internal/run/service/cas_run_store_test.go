package service

import (
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/run/models"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// casRunStore wraps fakePipelineRunStore with a real phase-guarded
// TransitionPhase so the CAS branches in CancelRun / SweepQueued / Redispatch
// / RerunTask are exercised under test. The bare fake has no TransitionPhase,
// which silently routes every CAS path in the service under test to its
// legacy non-CAS fallback.
type casRunStore struct {
	*fakePipelineRunStore
	mu sync.Mutex
}

func newCasRunStore() *casRunStore {
	return &casRunStore{fakePipelineRunStore: newFakePipelineRunStore()}
}

func (c *casRunStore) TransitionPhase(id uuid.UUID, from []string, to runnerapi.PipelineRunPhase, msg string, completion *time.Time) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.runs[id]
	if !ok {
		return 0, gorm.ErrRecordNotFound
	}
	allowed := false
	for _, f := range from {
		if string(r.Phase) == f {
			allowed = true
			break
		}
	}
	if !allowed {
		return 0, nil
	}
	r.Phase = to
	r.Message = msg
	r.CompletionTime = completion
	return 1, nil
}

// controlServiceCAS is controlService backed by a CAS-aware run store.
func controlServiceCAS(run *models.PipelineRun) (*PipelineRunService, *casRunStore) {
	rs := newCasRunStore()
	if run != nil {
		_ = rs.Create(run)
	}
	store := newFakeDispatchStore()
	if run != nil {
		_ = store.Create(&models.DispatchJob{PipelineRunID: run.ID, EnvironmentID: run.EnvironmentID,
			Kind: models.DispatchKindApply, ExecKind: models.ExecKindKubernetes,
			State:   models.DispatchJobCompleted,
			Payload: []byte(`{"name":"pr","namespace":"sdp-runs","spec":{"pipelineRef":"p","tasks":[{"name":"build","type":"Build"}]}}`)})
	}
	return &PipelineRunService{
		repo:            rs,
		taskRepo:        taskRunStoreWithTask{},
		dispatchRepo:    store,
		environmentMeta: anyEnvMeta{},
	}, rs
}

var _ phaseCASStore = (*casRunStore)(nil)
var _ = common.Pagination{}
