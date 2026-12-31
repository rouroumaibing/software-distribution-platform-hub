package service

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
)

// 变量组的 parent-liveness（R4）与 PUT 白名单（R2'）：sqlite 内存库 + 手写 DDL
// （模型 ID 带 PG 专属 gen_random_uuid()，与 env_config_test 同口径）。唯一冲突
// 的 409 映射由 PG 测试负责——sqlite 的 UNIQUE 报错文本不含 SQLSTATE 23505。

func newVariableGroupTestService(t *testing.T) (*VariableGroupService, *gorm.DB) {
	t.Helper()
	dsn := "file:vg_" + uuid.NewString() + "?mode=memory&cache=private"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, ddl := range []string{
		`CREATE TABLE service_groups (
			id TEXT PRIMARY KEY, org_id TEXT NOT NULL, name TEXT NOT NULL,
			description TEXT, created_at DATETIME, updated_at DATETIME
		)`,
		`CREATE TABLE variable_groups (
			id TEXT PRIMARY KEY, service_group_id TEXT NOT NULL, name TEXT NOT NULL,
			description TEXT, variables BLOB, created_by TEXT,
			created_at DATETIME, updated_at DATETIME,
			UNIQUE (service_group_id, name)
		)`,
	} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("create table: %v", err)
		}
	}
	return NewVariableGroupService(repository.NewVariableGroupRepository(db)), db
}

func vgCode(t *testing.T, err error) int {
	t.Helper()
	ae, ok := err.(*common.APIError)
	if !ok {
		t.Fatalf("want *common.APIError, got %T (%v)", err, err)
	}
	return ae.Code
}

// serviceGroupId 指向不存在的服务群 → 404，且不插行。
func TestVariableGroupCreate_RejectsUnknownServiceGroup(t *testing.T) {
	svc, db := newVariableGroupTestService(t)
	row := &models.VariableGroup{ID: uuid.New(), ServiceGroupID: uuid.New(), Name: "shared"}
	err := svc.Create(row, "u")
	if code := vgCode(t, err); code != http.StatusNotFound {
		t.Fatalf("want 404 for unknown service group, got %d", code)
	}
	var n int64
	_ = db.Table("variable_groups").Count(&n).Error
	if n != 0 {
		t.Fatalf("row persisted despite unknown parent: %d", n)
	}
}

// 父群存在 → 成功，created_by 落库。
func TestVariableGroupCreate_SucceedsWhenParentExists(t *testing.T) {
	svc, db := newVariableGroupTestService(t)
	gid := uuid.New()
	if err := db.Table("service_groups").Create(map[string]any{"id": gid, "org_id": uuid.New(), "name": "g"}).Error; err != nil {
		t.Fatalf("seed service group: %v", err)
	}
	row := &models.VariableGroup{ID: uuid.New(), ServiceGroupID: gid, Name: "shared"}
	if err := svc.Create(row, "alice"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := svc.Get(row.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.CreatedBy != "alice" {
		t.Fatalf("created_by = %q, want alice", got.CreatedBy)
	}
}

// partial PUT 只带 description：name / variables / serviceGroupId 保留现值。
func TestVariableGroupUpdate_PartialPUTKeepsOmitted(t *testing.T) {
	svc, db := newVariableGroupTestService(t)
	gid := uuid.New()
	_ = db.Table("service_groups").Create(map[string]any{"id": gid, "org_id": uuid.New(), "name": "g"})
	row := &models.VariableGroup{ID: uuid.New(), ServiceGroupID: gid, Name: "shared", Description: "旧", Variables: []byte(`[{"key":"a","value":"1"}]`)}
	if err := svc.Create(row, "alice"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	in := &models.VariableGroup{Description: "新"}
	if err := svc.Update(row.ID, in, map[string]json.RawMessage{"description": json.RawMessage(`"新"`)}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, _ := svc.Get(row.ID)
	if got.Name != "shared" || string(got.Variables) != `[{"key":"a","value":"1"}]` || got.ServiceGroupID != gid {
		t.Fatalf("omitted keys overwritten: %+v", got)
	}
	if got.Description != "新" {
		t.Fatalf("description not applied: %q", got.Description)
	}
}

// 带了 serviceGroupId 也不生效：PUT 不是迁移变量组的入口。
func TestVariableGroupUpdate_ServiceGroupIDNotWritable(t *testing.T) {
	svc, db := newVariableGroupTestService(t)
	gid := uuid.New()
	_ = db.Table("service_groups").Create(map[string]any{"id": gid, "org_id": uuid.New(), "name": "g"})
	row := &models.VariableGroup{ID: uuid.New(), ServiceGroupID: gid, Name: "shared"}
	_ = svc.Create(row, "alice")
	other := uuid.NewString()
	in := &models.VariableGroup{}
	_ = json.Unmarshal([]byte(`{"serviceGroupId":"`+other+`"}`), in)
	if err := svc.Update(row.ID, in, map[string]json.RawMessage{"serviceGroupId": json.RawMessage(`"` + other + `"`)}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, _ := svc.Get(row.ID)
	if got.ServiceGroupID != gid {
		t.Fatalf("serviceGroupId changed via PUT: %s", got.ServiceGroupID)
	}
}

// 提交空 name → 400。
func TestVariableGroupUpdate_EmptyNameRejected(t *testing.T) {
	svc, db := newVariableGroupTestService(t)
	gid := uuid.New()
	_ = db.Table("service_groups").Create(map[string]any{"id": gid, "org_id": uuid.New(), "name": "g"})
	row := &models.VariableGroup{ID: uuid.New(), ServiceGroupID: gid, Name: "shared"}
	_ = svc.Create(row, "alice")
	err := svc.Update(row.ID, &models.VariableGroup{}, map[string]json.RawMessage{"name": json.RawMessage(`""`)})
	if code := vgCode(t, err); code != http.StatusBadRequest {
		t.Fatalf("want 400 for empty name, got %d", code)
	}
	got, _ := svc.Get(row.ID)
	if got.Name != "shared" {
		t.Fatalf("name blanked on rejected update: %q", got.Name)
	}
}
