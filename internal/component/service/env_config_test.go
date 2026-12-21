package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
)

// EnvConfigService 持有两个具体仓储（非接口），行为涉及事务内版本分配与
// OnConflict upsert，所以用内存 sqlite 走真库而非 fake——两个仓储只用
// GORM 通用 API（clause.Locking / clause.OnConflict），sqlite 均支持。
// 行锁的**互斥语义** sqlite 测不出，那是 PG 语义测试（*_TEST_DSN）的职责；
// 这里钉的是读写路径与校验分支。

// newEnvConfigTestService 用内存 sqlite 搭两个仓储。不走 AutoMigrate：模型
// 的 ID 列带 PG 专属默认值 gen_random_uuid()，sqlite 解析不了，所以这里手写
// 两张表的 DDL（列名/类型与 0027、0029 迁移对齐）。sqlite 侧的 ID 默认值用
// randomblob 表达式替代——它只需非空唯一，不是 uuid 格式；**ID 生成策略属于
// PG 语义，归 *_TEST_DSN 的 PG 测试管，sqlite 测不出**。
func newEnvConfigTestService(t *testing.T) (*EnvConfigService, *gorm.DB) {
	t.Helper()
	// 每个测试一个独立内存库：cache=shared 会让所有测试共享同一份 schema，
	// 第二个 Create TABLE 就撞 already exists。
	dsn := fmt.Sprintf("file:envcfg_%s?mode=memory&cache=private", uuid.NewString())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, ddl := range []string{
		`CREATE TABLE component_env_configs (
			id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
			component_id TEXT NOT NULL, environment_id TEXT NOT NULL,
			version INTEGER NOT NULL, comment TEXT,
			overrides BLOB NOT NULL, base_chart_values BLOB NOT NULL, secret_refs BLOB NOT NULL,
			created_by TEXT, created_at DATETIME NOT NULL,
			UNIQUE (component_id, environment_id, version)
		)`,
		// "values" 在 sqlite 是保留字（VALUES 子句），必须引号；PG 不保留。
		`CREATE TABLE component_chart_values (
			component_id TEXT PRIMARY KEY, "values" BLOB NOT NULL,
			source TEXT, chart_name TEXT, chart_version TEXT, last_run_id TEXT,
			updated_at DATETIME NOT NULL
		)`,
	} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("create table: %v", err)
		}
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
	svc := NewEnvConfigService(repository.NewEnvConfigRepository(db), repository.NewChartValuesRepository(db))
	return svc, db
}

var (
	chartJSON = `{"image":{"repository":"hub","tag":"1.0"},"replicas":2,"hosts":["a.example.com"],"resources":{"limits":{"cpu":"1"}}}`
)

func seedChart(t *testing.T, svc *EnvConfigService, componentID uuid.UUID, values string) {
	t.Helper()
	runID := uuid.New()
	if err := svc.UpsertChartValues(componentID, json.RawMessage(values), "pkg-1.0.tgz", "demo", "1.0", &runID); err != nil {
		t.Fatalf("UpsertChartValues: %v", err)
	}
}

func TestSave_RejectsUnknownKeysWithReasons(t *testing.T) {
	svc, _ := newEnvConfigTestService(t)
	cid, eid := uuid.New(), uuid.New()
	seedChart(t, svc, cid, chartJSON)

	_, err := svc.Save(cid, eid, json.RawMessage(`{"image":{"tag":"2.0"},"replicaZ":1,"nope.x":true}`), nil, "", nil)
	if err == nil {
		t.Fatalf("want 400 for unknown keys, got nil")
	}
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("want *common.APIError, got %T (%v)", err, err)
	}
	if ae.Code != 400 {
		t.Errorf("want HTTP 400, got %d", ae.Code)
	}
	// component=05 / 400 / seq 4：错误码是 console 判定的契约，钉住不漂移。
	if ae.ErrorCode != "ERR.05400004" {
		t.Errorf("errorCode = %s, want ERR.05400004", ae.ErrorCode)
	}
	if len(ae.Reasons) != 1 {
		t.Fatalf("want exactly one reason listing the keys, got %v", ae.Reasons)
	}
	for _, k := range []string{"replicaZ", "nope.x"} {
		if !strings.Contains(ae.Reasons[0], k) {
			t.Errorf("reason must name offending key %q: %q", k, ae.Reasons[0])
		}
	}
	if strings.Contains(ae.Reasons[0], "image.tag") {
		t.Errorf("reason must not list a known key: %q", ae.Reasons[0])
	}
	// 被拒的 Save 不得留下任何版本。
	if v, _ := svc.repo.ListVersions(cid, eid, 0); len(v) != 0 {
		t.Errorf("rejected save must not append a version, got %d rows", len(v))
	}
}

func TestSave_SkipsValidationWhenComponentHasNoChart(t *testing.T) {
	svc, _ := newEnvConfigTestService(t)
	cid, eid := uuid.New(), uuid.New()

	got, err := svc.Save(cid, eid, json.RawMessage(`{"anything":{"x":"1"}}`), nil, "", nil)
	if err != nil {
		t.Fatalf("no chart recorded → nothing to validate against, want success, got %v", err)
	}
	if got.Version != 1 {
		t.Errorf("first save must be v1, got v%d", got.Version)
	}
}

func TestSave_SnapshotsBaseChartValuesAndExposesNewKeysLater(t *testing.T) {
	svc, _ := newEnvConfigTestService(t)
	cid, eid := uuid.New(), uuid.New()
	seedChart(t, svc, cid, chartJSON)

	got, err := svc.Save(cid, eid, json.RawMessage(`{"replicas":4}`), nil, "", nil)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if len(got.NewKeys) != 0 {
		t.Errorf("just-saved version must have no new keys, got %v", got.NewKeys)
	}
	if len(got.Overridden) != 1 || got.Overridden[0] != "replicas" {
		t.Errorf("overridden = %v, want [replicas]", got.Overridden)
	}
	if got.Merged["image"].(map[string]any)["tag"] != "1.0" {
		t.Errorf("merged must carry chart default for untouched key, got %v", got.Merged["image"])
	}

	// 下一次 Build 给 chart 加了键：同一版本现在应标出「新增」。
	next := `{"image":{"repository":"hub","tag":"1.0"},"replicas":2,"hosts":["a.example.com"],"resources":{"limits":{"cpu":"1","memory":"1Gi"}}}`
	seedChart(t, svc, cid, next)

	again, err := svc.Get(cid, eid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(again.NewKeys) != 1 || again.NewKeys[0] != "resources.limits.memory" {
		t.Errorf("after chart gained a key, NewKeys = %v, want [resources.limits.memory]", again.NewKeys)
	}
	if again.Version != got.Version {
		t.Errorf("reading must not append a version: got v%d want v%d", again.Version, got.Version)
	}
}

func TestGet_NoDocumentRendersChartDefaults(t *testing.T) {
	svc, _ := newEnvConfigTestService(t)
	cid, eid := uuid.New(), uuid.New()
	seedChart(t, svc, cid, chartJSON)

	got, err := svc.Get(cid, eid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Version != 0 {
		t.Errorf("no document → version 0, got %d", got.Version)
	}
	if len(got.Overrides) != 0 || len(got.Overridden) != 0 {
		t.Errorf("no document → empty overrides/overridden, got %v / %v", got.Overrides, got.Overridden)
	}
	if got.Merged["replicas"] != float64(2) {
		t.Errorf("merged must equal chart defaults, got replicas=%v", got.Merged["replicas"])
	}
	if got.NewKeys == nil || got.StaleKeys == nil {
		t.Errorf("slice fields must be non-nil for a stable JSON shape ([] not null)")
	}
}

func TestUpsertChartValues_ReplacesAndRecordsSource(t *testing.T) {
	svc, _ := newEnvConfigTestService(t)
	cid := uuid.New()
	seedChart(t, svc, cid, chartJSON)
	runID := uuid.New()
	if err := svc.UpsertChartValues(cid, json.RawMessage(`{"replicas":9}`), "pkg-2.0.tgz", "demo", "2.0", &runID); err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	doc, err := svc.ChartValues(cid)
	if err != nil {
		t.Fatalf("ChartValues: %v", err)
	}
	if doc["replicas"] != float64(9) {
		t.Errorf("upsert must replace the whole document, got %v", doc)
	}
	if _, has := doc["image"]; has {
		t.Errorf("upsert must replace, not merge: stale image key survived: %v", doc)
	}
	var row models.ComponentChartValues
	if err := svc.chartRepoGet(&row, cid); err != nil {
		t.Fatalf("load row: %v", err)
	}
	if row.ChartVersion != "2.0" || row.Source != "pkg-2.0.tgz" || row.LastRunID == nil || *row.LastRunID != runID {
		t.Errorf("source metadata not recorded: %+v", row)
	}
}

func TestUpsertChartValues_RejectsNonObject(t *testing.T) {
	svc, _ := newEnvConfigTestService(t)
	if err := svc.UpsertChartValues(uuid.New(), json.RawMessage(`[1,2]`), "s", "n", "v", nil); err == nil {
		t.Fatalf("array is not a values document, want 400")
	} else if ae, ok := err.(*common.APIError); !ok || ae.Code != 400 {
		t.Fatalf("want 400 APIError, got %T %v", err, err)
	}
}

// chartRepoGet is a test-only accessor: the service intentionally does not
// expose the raw row, but the source columns are part of the contract.
func (s *EnvConfigService) chartRepoGet(dst *models.ComponentChartValues, componentID uuid.UUID) error {
	row, err := s.chartRepo.Get(componentID)
	if err != nil {
		return err
	}
	if row == nil {
		return gorm.ErrRecordNotFound
	}
	*dst = *row
	return nil
}

// sameValuesDoc must be insensitive to the way PostgreSQL's jsonb type
// re-renders a document on read: a space after every ':' and ',' and keys
// reordered (shorter keys first). A byte comparison fails on both, which made
// Save append a version on every call even with an unchanged body.
func TestSameValuesDoc_IgnoresJsonbRendering(t *testing.T) {
	// What the service marshals (encoding/json: compact, insertion order).
	fresh := json.RawMessage(`{"image":{"tag":"2.0"},"replicas":3,"b":true,"a":"x"}`)
	// What jsonb hands back for the same document.
	pgRendered := json.RawMessage(`{"a": "x", "b": true, "image": {"tag": "2.0"}, "replicas": 3}`)
	if !sameValuesDoc(fresh, pgRendered) {
		t.Fatalf("jsonb-rendered document must compare equal to the marshalled one")
	}
}

func TestSameValuesDoc_DetectsRealChanges(t *testing.T) {
	cases := []struct{ name, a, b string }{
		{"value changed", `{"replicas":3}`, `{"replicas":4}`},
		{"key added", `{"replicas":3}`, `{"replicas":3,"x":1}`},
		{"key removed", `{"replicas":3,"x":1}`, `{"replicas":3}`},
		{"type changed", `{"tag":"2.0"}`, `{"tag":2.0}`},
		{"nested change", `{"image":{"tag":"1"}}`, `{"image":{"tag":"2"}}`},
		{"null vs missing", `{"x":null}`, `{}`},
	}
	for _, c := range cases {
		if sameValuesDoc(json.RawMessage(c.a), json.RawMessage(c.b)) {
			t.Errorf("%s: must not compare equal", c.name)
		}
	}
}

func TestSameValuesDoc_UndecodableNeverEqual(t *testing.T) {
	if sameValuesDoc(json.RawMessage(`{`), json.RawMessage(`{`)) {
		t.Fatalf("two undecodable documents must not compare equal")
	}
}
