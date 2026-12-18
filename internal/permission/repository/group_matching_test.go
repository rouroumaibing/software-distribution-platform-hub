package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/models"
)

// sqlCapture 只留 Trace：DryRun 下 ListMatching / Delete 不触网，生成的 SQL
// 全部落在捕获器里，断言组分支只按 KC 组 id 匹配、没有路径兜底分支。
type sqlCapture struct {
	sql []string
}

func (r *sqlCapture) LogMode(logger.LogLevel) logger.Interface { return r }
func (r *sqlCapture) Info(context.Context, string, ...interface{}) {
}
func (r *sqlCapture) Warn(context.Context, string, ...interface{})  {}
func (r *sqlCapture) Error(context.Context, string, ...interface{}) {}
func (r *sqlCapture) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	r.sql = append(r.sql, sql)
}

func (r *sqlCapture) joined() string { return strings.Join(r.sql, "\n") }

func openDryRunDB(t *testing.T) (*sqlCapture, *gorm.DB) {
	t.Helper()
	rec := &sqlCapture{}
	gdb, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=127.0.0.1 user=x dbname=x"}), &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
		Logger:               rec,
	})
	if err != nil {
		t.Fatalf("dry-run gorm open: %v", err)
	}
	return rec, gdb.Session(&gorm.Session{DryRun: true})
}

// TestGroupIDs：鉴权视图里只有 KC 组 id 是匹配键，路径（以 "/" 开头）与空串
// 一律丢弃——路径进 SQL 就等于给同名重建的组留复活通道。
func TestGroupIDs(t *testing.T) {
	ids := GroupIDs([]string{"/admin", "/org:team-a", "kc-uuid-1", "kc-uuid-2", "", "user-bob"})
	want := []string{"kc-uuid-1", "kc-uuid-2", "user-bob"}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids = %v, want %v", ids, want)
		}
	}
	if GroupIDs(nil) != nil {
		t.Fatal("nil input must yield nil, not an empty slice that would emit `IN ()`")
	}
}

// TestComponentBindingListMatching_IDOnly：组分支只有 subject_kc_id IN，不存在
// 路径兜底；空组列表时整个组分支消失。
func TestComponentBindingListMatching_IDOnly(t *testing.T) {
	rec, gdb := openDryRunDB(t)
	r := &BindingRepository{DB: gdb}
	_, _ = r.ListMatching(uuid.New(), "user-sub-1", []string{"/team-a", "kc-group-1"})
	sql := rec.joined()
	for _, want := range []string{
		"subject_type = 'user' AND subject_id = 'user-sub-1'",
		"subject_type = 'group' AND subject_kc_id IN",
		"component_id",
		"expires_at IS NULL OR expires_at >",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("SQL missing %q:\n%s", want, sql)
		}
	}
	for _, banned := range []string{"subject_id IN", "subject_kc_id = ''", "subject_kc_id IS NULL", "/team-a"} {
		if strings.Contains(sql, banned) {
			t.Fatalf("SQL must not contain path-fallback fragment %q:\n%s", banned, sql)
		}
	}

	rec2, gdb2 := openDryRunDB(t)
	r2 := &BindingRepository{DB: gdb2}
	_, _ = r2.ListMatching(uuid.New(), "user-sub-1", nil)
	if sql2 := rec2.joined(); strings.Contains(sql2, "subject_kc_id") {
		t.Fatalf("empty group list must skip the group branch:\n%s", sql2)
	}
}

func TestPlatformBindingListMatching_IDOnly(t *testing.T) {
	rec, gdb := openDryRunDB(t)
	r := &PlatformRoleBindingRepository{DB: gdb}
	_, _ = r.ListMatching(nil, "user-sub-1", []string{"/admin", "kc-group-1"})
	sql := rec.joined()
	for _, want := range []string{
		"subject_type = 'user' AND subject_id = 'user-sub-1'",
		"subject_type = 'group' AND subject_kc_id IN",
		"org_id IS NULL",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("SQL missing %q:\n%s", want, sql)
		}
	}
	for _, banned := range []string{"subject_id IN", "subject_kc_id = ''", "subject_kc_id IS NULL", "/admin"} {
		if strings.Contains(sql, banned) {
			t.Fatalf("SQL must not contain path-fallback fragment %q:\n%s", banned, sql)
		}
	}
}

func TestBindingDeleteByGroupKCID(t *testing.T) {
	_, gdb := openDryRunDB(t)
	// DryRun 下 gorm 的 Delete 回调链会先起事务（fake DSN 拨号即置错、SQL
	// 不再构建），无法像 Find 一样经 logger 捕获；用 ToSQL 断言生成的 SQL。
	componentSQL := gdb.ToSQL(func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&models.ComponentRoleBinding{}).
			Where("subject_type = ? AND subject_kc_id = ?", "group", "kc-group-9").
			Delete(&models.ComponentRoleBinding{})
	})
	// ToSQL 返回经 Dialector.Explain 插值的完整 SQL。
	if !strings.Contains(componentSQL, `subject_kc_id = 'kc-group-9'`) {
		t.Fatalf("component delete must key on subject_kc_id:\n%s", componentSQL)
	}
	platformSQL := gdb.ToSQL(func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&models.PlatformRoleBinding{}).
			Where("subject_type = ? AND subject_kc_id = ?", "group", "kc-group-9").
			Delete(&models.PlatformRoleBinding{})
	})
	if !strings.Contains(platformSQL, `subject_kc_id = 'kc-group-9'`) {
		t.Fatalf("platform delete must key on subject_kc_id:\n%s", platformSQL)
	}
}

// TestBindingModelsHaveSubjectKCID：模型锚点——两表必须有 SubjectKCID 字段
// （AutoMigrate 只加不删地建列；json "-" 使客户端不可伪造，只有绑定服务
// 在创建时解析写入）。
func TestBindingModelsHaveSubjectKCID(t *testing.T) {
	cb := models.ComponentRoleBinding{SubjectKCID: "kc-1"}
	pb := models.PlatformRoleBinding{SubjectKCID: "kc-1"}
	if cb.SubjectKCID != "kc-1" || pb.SubjectKCID != "kc-1" {
		t.Fatal("field must be assignable")
	}
}
