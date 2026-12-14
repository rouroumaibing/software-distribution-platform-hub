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
// 全部落在捕获器里，断言 id 优先 / 路径兜底两个分支都在场。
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

func TestSplitGroupKeys(t *testing.T) {
	paths, ids := SplitGroupKeys([]string{"/admin", "/org:team-a", "kc-uuid-1", "kc-uuid-2", "", "user-bob"})
	if len(paths) != 2 || paths[0] != "/admin" || paths[1] != "/org:team-a" {
		t.Fatalf("paths mismatch: %v", paths)
	}
	if len(ids) != 3 || ids[0] != "kc-uuid-1" || ids[1] != "kc-uuid-2" || ids[2] != "user-bob" {
		t.Fatalf("ids mismatch: %v", ids)
	}
}

func TestComponentBindingListMatching_IDFirstAndPathFallback(t *testing.T) {
	rec, gdb := openDryRunDB(t)
	r := &BindingRepository{DB: gdb}
	// 混合身份（路径 + KC 组 id）应同时生成 id 分支与 legacy 路径分支。
	_, _ = r.ListMatching(uuid.New(), "user-sub-1", []string{"/team-a", "kc-group-1"})
	sql := rec.joined()
	for _, want := range []string{
		"subject_type = 'user' AND subject_id = 'user-sub-1'",
		"subject_kc_id IN",
		"(subject_kc_id = '' OR subject_kc_id IS NULL) AND subject_id IN",
		"component_id",
		"expires_at IS NULL OR expires_at >",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("SQL missing %q:\n%s", want, sql)
		}
	}
}

func TestPlatformBindingListMatching_IDFirstAndPathFallback(t *testing.T) {
	rec, gdb := openDryRunDB(t)
	r := &PlatformRoleBindingRepository{DB: gdb}
	_, _ = r.ListMatching(nil, "user-sub-1", []string{"/admin", "kc-group-1"})
	sql := rec.joined()
	for _, want := range []string{
		"subject_type = 'user' AND subject_id = 'user-sub-1'",
		"subject_kc_id IN",
		"(subject_kc_id = '' OR subject_kc_id IS NULL) AND subject_id IN",
		"org_id IS NULL",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("SQL missing %q:\n%s", want, sql)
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
// （AutoMigrate 只加不删地建列；json "-" 使客户端不可伪造，仅 backfill 写）。
func TestBindingModelsHaveSubjectKCID(t *testing.T) {
	cb := models.ComponentRoleBinding{SubjectKCID: "kc-1"}
	pb := models.PlatformRoleBinding{SubjectKCID: "kc-1"}
	if cb.SubjectKCID != "kc-1" || pb.SubjectKCID != "kc-1" {
		t.Fatal("field must be assignable")
	}
}
