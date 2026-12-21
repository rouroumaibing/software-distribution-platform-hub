package service

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
)

// Save 的去重必须对 jsonb 的回读形态免疫。overrides / secret_refs 两列是
// jsonb，PostgreSQL 读出时会在 ':' 与 ',' 后加空格并重排对象键；用字节串
// 比对会让「同一份文档」永远不等，每次保存都追加一个空版本。
//
// sqlite 把 JSON 列当 TEXT 原样存，测不出这个差异（字节比对在 sqlite 上
// 恰好成立），所以这条契约钉在 PG 上。需要 COMPONENT_ENV_CONFIG_TEST_DSN；
// 未设置则跳过。
func TestSave_IdenticalBodyIsNoOp_OnPostgres(t *testing.T) {
	dsn := os.Getenv("COMPONENT_ENV_CONFIG_TEST_DSN")
	if dsn == "" {
		t.Skip("COMPONENT_ENV_CONFIG_TEST_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := db.AutoMigrate(&models.ComponentEnvConfig{}, &models.ComponentChartValues{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	svc := NewEnvConfigService(repository.NewEnvConfigRepository(db), repository.NewChartValuesRepository(db))
	cid, eid := uuid.New(), uuid.New()
	runID := uuid.New()
	if err := svc.UpsertChartValues(cid, json.RawMessage(chartJSON), "pkg.tgz", "demo", "1.0", &runID); err != nil {
		t.Fatalf("seed chart: %v", err)
	}
	body := json.RawMessage(`{"image":{"tag":"2.0"},"replicas":3,"hosts":["a.example.com"],"resources":{"limits":{"cpu":"2"}}}`)

	first, err := svc.Save(cid, eid, body, nil, "first", nil)
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	// Prove the row really came back in jsonb form (not compact bytes), so the
	// assertion below is about the rendering and not a trivial pass.
	var raw string
	if err := db.Raw(`select overrides::text from component_env_configs where component_id = ? and version = ?`, cid, first.Version).Scan(&raw).Error; err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if raw == string(body) {
		t.Fatalf("expected jsonb to re-render the document, got identical bytes %q", raw)
	}

	again, err := svc.Save(cid, eid, body, nil, "again", nil)
	if err != nil {
		t.Fatalf("second save: %v", err)
	}
	if again.Version != first.Version {
		t.Errorf("identical body must be a no-op: got v%d, want v%d", again.Version, first.Version)
	}
	rows, err := svc.repo.ListVersions(cid, eid, 0)
	if err != nil {
		t.Fatalf("list versions: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("identical body must not append a version, got %d rows", len(rows))
	}

	// A real change still appends.
	changed, err := svc.Save(cid, eid, json.RawMessage(`{"image":{"tag":"2.1"},"replicas":3,"hosts":["a.example.com"],"resources":{"limits":{"cpu":"2"}}}`), nil, "changed", nil)
	if err != nil {
		t.Fatalf("third save: %v", err)
	}
	if changed.Version != first.Version+1 {
		t.Errorf("changed body must append: got v%d, want v%d", changed.Version, first.Version+1)
	}
	// secretRefs alone count as a change too.
	withRef, err := svc.Save(cid, eid, json.RawMessage(`{"image":{"tag":"2.1"},"replicas":3,"hosts":["a.example.com"],"resources":{"limits":{"cpu":"2"}}}`), json.RawMessage(`{"image.tag":{"ref":"c1","secret":"s","key":"k"}}`), "ref", nil)
	if err != nil {
		t.Fatalf("fourth save: %v", err)
	}
	if withRef.Version != changed.Version+1 {
		t.Errorf("adding a secretRef must append: got v%d, want v%d", withRef.Version, changed.Version+1)
	}
}
