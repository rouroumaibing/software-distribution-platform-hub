package service

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/pipeline/repository"
	runnerapi "github.com/rouroumaibing/software-distribution-platform-hub/internal/runner/exec/api/v1"
)

// 复现 console 的真实调用形态：PipelineEditorView 在拖拽排序时对每个任务发
// PUT /tasks/:id，payload 只有 {displayOrder}。Update 对未提交的字段保留现值
// （StageID 强制、JSON 列 keep），唯独 type 走白名单校验——漏传即空串即 400，
// 排序整体失败。
//
// 需要 TASK_TEMPLATE_TEST_DSN（PG）；未设置则跳过。
func TestUpdate_OmittedTypeKeepsCurrentValue(t *testing.T) {
	dsn := os.Getenv("TASK_TEMPLATE_TEST_DSN")
	if dsn == "" {
		t.Skip("TASK_TEMPLATE_TEST_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.PipelineTaskTemplate{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := repository.NewTaskTemplateRepository(db)
	stageID := uuid.New()
	pipelineID := uuid.New()
	// Update 经 stages.EnvTypeOf 判定 vm 字段掩码：stage → pipeline → envType。
	// 复用 stage_guard_test 的 fake（envType 为空 = kubernetes，不触发掩码）。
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

	existing := &models.PipelineTaskTemplate{
		StageID:      stageID,
		Name:         "unit",
		Type:         runnerapi.TaskTypeBuild,
		DisplayOrder: 1,
		Command:      []byte(`["make"]`),
		Args:         []byte(`["test"]`),
		Produces:     []byte(`[]`),
		Consumes:     []byte(`[]`),
		RetryPolicy:  []byte(`{"maxRetries":0}`),
	}
	// 直接经 repo 落种子行：Create 路径要经 stages.EnsureStageExists（父链校验），
	// 而 Update 不碰 stages，这里只需要一行现值。
	if err := repo.Create(existing); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 漏传 type：JSON 解码后 Type 为空串，只有 displayOrder 是新值。
	in := &models.PipelineTaskTemplate{DisplayOrder: 2}
	err = svc.Update(existing.ID, in, map[string]json.RawMessage{"displayOrder": json.RawMessage("2")})

	apiErr, ok := err.(*common.APIError)
	if ok && apiErr.Code == http.StatusBadRequest && strings.HasSuffix(apiErr.ErrorCode, "400011") {
		t.Fatalf("Update rejected a payload that omits type (400/400011): a reorder-only PUT from the console fails; type must keep its current value when omitted")
	}
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	var row models.PipelineTaskTemplate
	if err := db.First(&row, "id = ?", existing.ID).Error; err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if row.Type != runnerapi.TaskTypeBuild {
		t.Fatalf("type: got %q, want the existing value kept", row.Type)
	}
	if row.DisplayOrder != 2 {
		t.Fatalf("displayOrder: got %d, want 2", row.DisplayOrder)
	}

	// 保留现值只针对「未提交」：显式传入非法 type 仍必须被白名单拦下，
	// 否则修复会把校验整体打开。
	err = svc.Update(existing.ID, &models.PipelineTaskTemplate{Type: "Deploy"}, map[string]json.RawMessage{"type": json.RawMessage(`"Deploy"`)})
	apiErr, ok = err.(*common.APIError)
	if !ok || apiErr.Code != http.StatusBadRequest {
		t.Fatalf("explicit invalid type: want 400 *common.APIError, got %v", err)
	}
}
