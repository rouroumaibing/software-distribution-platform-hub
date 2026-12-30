package service

import (
	"encoding/json"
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

// hub#125 (+ follow-up): PUT /tasks/:id only overwrites the columns whose
// top-level key is present in the body. The repository's Save writes every
// column, and the console routinely sends partial payloads (reorder sends
// {displayOrder} alone), so the previous keep-on-omitted field list let any
// unlisted column be blanked — name first, then image / scriptPath /
// timeoutSeconds / privileged / resources. A blanked image makes the task's
// next run fail with "Job invalid: image: Required value".
//
// Needs TASK_TEMPLATE_TEST_DSN (PG); skipped when unset.
func TestUpdate_PartialBodyOnlyOverwritesPresentKeys(t *testing.T) {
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
		Base:           common.Base{CreatedAt: created},
		StageID:        stageID,
		Name:           "unit",
		Type:           runnerapi.TaskTypeBuild,
		DisplayOrder:   1,
		Image:          "postgres:16-alpine",
		ScriptPath:     "scripts/run.sh",
		TimeoutSeconds: 120,
		Privileged:     true,
		Command:        []byte(`["make"]`),
		Args:           []byte(`["test"]`),
		Produces:       []byte(`[]`),
		Consumes:       []byte(`[]`),
		RetryPolicy:    []byte(`{"maxRetries":0}`),
		Resources:      []byte(`{"requests":{"cpu":"1"}}`),
	}
	if err := repo.Create(existing); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// A reorder-only PUT: the sole key is displayOrder.
	in := &models.PipelineTaskTemplate{DisplayOrder: 2}
	present := map[string]json.RawMessage{"displayOrder": json.RawMessage("2")}
	if err := svc.Update(existing.ID, in, present); err != nil {
		t.Fatalf("Update: %v", err)
	}

	var row models.PipelineTaskTemplate
	if err := db.First(&row, "id = ?", existing.ID).Error; err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if row.DisplayOrder != 2 {
		t.Fatalf("displayOrder: got %d, want 2 (the one submitted key must apply)", row.DisplayOrder)
	}
	checks := []struct {
		label string
		got   any
		want  any
	}{
		{"name", row.Name, "unit"},
		{"createdAt", row.CreatedAt.Unix(), created.Unix()},
		{"image", row.Image, "postgres:16-alpine"},
		{"scriptPath", row.ScriptPath, "scripts/run.sh"},
		{"timeoutSeconds", row.TimeoutSeconds, 120},
		{"privileged", row.Privileged, true},
		{"command", string(row.Command), `["make"]`},
		{"args", string(row.Args), `["test"]`},
		{"resources", canonicalJSON(t, row.Resources), canonicalJSON(t, []byte(`{"requests":{"cpu":"1"}}`))},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("REPRODUCED hub#125: partial PUT overwrote %s: got %v, want %v", c.label, c.got, c.want)
		}
	}

	// Submitted keys do overwrite — present-key gating must not freeze the row.
	in = &models.PipelineTaskTemplate{Name: "renamed", Image: "alpine:3", TimeoutSeconds: 0}
	present = map[string]json.RawMessage{"name": json.RawMessage(`"renamed"`), "image": json.RawMessage(`"alpine:3"`), "timeoutSeconds": json.RawMessage("0")}
	if err := svc.Update(existing.ID, in, present); err != nil {
		t.Fatalf("overwrite Update: %v", err)
	}
	if err := db.First(&row, "id = ?", existing.ID).Error; err != nil {
		t.Fatalf("re-read after overwrite: %v", err)
	}
	if row.Name != "renamed" || row.Image != "alpine:3" || row.TimeoutSeconds != 0 {
		t.Fatalf("submitted keys must win: name=%q image=%q timeout=%d", row.Name, row.Image, row.TimeoutSeconds)
	}
	if row.ScriptPath != "scripts/run.sh" {
		t.Fatalf("unsubmitted key must still keep its value across an overwrite: scriptPath=%q", row.ScriptPath)
	}
	if !row.CreatedAt.Equal(created) {
		t.Fatalf("created_at must stay the creation fact: got %v, want %v", row.CreatedAt, created)
	}

	// created_at is never taken from the body even when the body carries one.
	bogus := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := svc.Update(existing.ID, &models.PipelineTaskTemplate{Base: common.Base{CreatedAt: bogus}}, map[string]json.RawMessage{"createdAt": json.RawMessage(`"2000-01-01T00:00:00Z"`)}); err != nil {
		t.Fatalf("bogus createdAt Update: %v", err)
	}
	if err := db.First(&row, "id = ?", existing.ID).Error; err != nil {
		t.Fatalf("re-read after bogus: %v", err)
	}
	if !row.CreatedAt.Equal(created) {
		t.Fatalf("created_at must ignore the body: got %v, want %v", row.CreatedAt, created)
	}
}

// canonicalJSON normalises a jsonb column's value for comparison: PostgreSQL
// re-flattens JSON on storage, so byte equality on a jsonb round-trip is not
// a valid assertion.
func canonicalJSON(t *testing.T, b []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("canonicalJSON: %v", err)
	}
	out, _ := json.Marshal(v)
	return string(out)
}
