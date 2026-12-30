package service

import (
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/repository"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// hub#125: PUT /tasks/:id with a partial body must keep the row's name and
// created_at. Update already treats ten omitted fields as "keep current",
// but name was not among them and the repository's Save writes every column —
// so a reorder-only PUT blanked the name, and two blanked names in one stage
// collide on the (stage_id, name) unique index. created_at was zeroed the
// same way and cannot be restored through the API afterwards.
//
// Needs TASK_TEMPLATE_TEST_DSN (PG); skipped when unset.
func TestUpdate_OmittedNameAndCreatedAtKeepCurrentValue(t *testing.T) {
	dsn := os.Getenv("TASK_TEMPLATE_TEST_DSN")
	if dsn == "" {
		t.Skip("TASK_TEMPLATE_TEST_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.AutoMigrate(&models.PipelineTaskTemplate{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := repository.NewTaskTemplateRepository(db)
	stageID := uuid.New()
	pipelineID := uuid.New()
	stages := NewStageService(
		&fakeStageStore{rows: map[uuid.UUID]models.PipelineStage{
			stageID: {ID: stageID, PipelineID: pipelineID},
		}},
		&fakePipelineParent{live: map[uuid.UUID]models.Pipeline{
			pipelineID: {ID: pipelineID},
		}},
		nil,
	)
	svc := NewTaskTemplateService(repo, stages)

	created := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	existing := &models.PipelineTaskTemplate{
		Base:         common.Base{CreatedAt: created},
		StageID:      stageID,
		Name:         "unit",
		Type:         runnerapi.TaskTypeBuild,
		DisplayOrder: 1,
		Command:      []byte(`["make"]`),
		Args:         []byte(`[]`),
		Produces:     []byte(`[]`),
		Consumes:     []byte(`[]`),
		RetryPolicy:  []byte(`{"maxRetries":0}`),
	}
	if err := repo.Create(existing); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// A reorder-only PUT: name and createdAt are absent from the payload.
	in := &models.PipelineTaskTemplate{DisplayOrder: 2}
	if err := svc.Update(existing.ID, in); err != nil {
		t.Fatalf("Update: %v", err)
	}

	var row models.PipelineTaskTemplate
	if err := db.First(&row, "id = ?", existing.ID).Error; err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if row.Name != "unit" {
		t.Fatalf("REPRODUCED hub#125: name blanked by a partial PUT: got %q, want the existing value kept", row.Name)
	}
	if !row.CreatedAt.Equal(created) {
		t.Fatalf("REPRODUCED hub#125: created_at rewritten by a partial PUT: got %v, want %v", row.CreatedAt, created)
	}
	if row.DisplayOrder != 2 {
		t.Fatalf("displayOrder: got %d, want 2", row.DisplayOrder)
	}

	// An explicit rename still works: keep-on-omitted must not block intent.
	if err := svc.Update(existing.ID, &models.PipelineTaskTemplate{Name: "renamed"}); err != nil {
		t.Fatalf("rename Update: %v", err)
	}
	if err := db.First(&row, "id = ?", existing.ID).Error; err != nil {
		t.Fatalf("re-read after rename: %v", err)
	}
	if row.Name != "renamed" {
		t.Fatalf("explicit rename: got %q, want renamed", row.Name)
	}
	if !row.CreatedAt.Equal(created) {
		t.Fatalf("created_at must stay the creation fact across a rename: got %v, want %v", row.CreatedAt, created)
	}

	// created_at is never taken from the body, even when the body carries one.
	bogus := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := svc.Update(existing.ID, &models.PipelineTaskTemplate{Base: common.Base{CreatedAt: bogus}}); err != nil {
		t.Fatalf("bogus createdAt Update: %v", err)
	}
	if err := db.First(&row, "id = ?", existing.ID).Error; err != nil {
		t.Fatalf("re-read after bogus: %v", err)
	}
	if !row.CreatedAt.Equal(created) {
		t.Fatalf("created_at must ignore the body: got %v, want %v", row.CreatedAt, created)
	}
}
