package db

import (
	"fmt"

	"gorm.io/gorm"
)

// ensurePlatformSettingsKeyUnique repairs legacy platform_settings tables that
// predate the unique key constraint.
//
// Setting.Key 在模型上是 primaryKey，但 AutoMigrate 只加不删——外部库既有表
// 若为无约束旧形态（key 可重复），OnConflict 的冲突目标不存在，双实例并发
// 登记会产生同 key 多行（artifact_fs_identity 实测复现）。修复口径仍守
// "只加不删"：去重（同 key 保留最小 ctid 行）+ 补唯一索引，不触碰其他列。
// 非 PG 方言（本地 sqlite 测试）不适用 ctid，直接跳过——新表由 AutoMigrate
// 按 primaryKey 建出，无需修复。
func ensurePlatformSettingsKeyUnique(gdb *gorm.DB) error {
	if gdb.Dialector.Name() != "postgres" {
		return nil
	}
	dedup := "DELETE FROM platform_settings a USING platform_settings b " +
		"WHERE a.key = b.key AND a.ctid > b.ctid"
	if err := gdb.Exec(dedup).Error; err != nil {
		return fmt.Errorf("platform_settings dedupe: %w", err)
	}
	idx := "CREATE UNIQUE INDEX IF NOT EXISTS uidx_platform_settings_key " +
		"ON platform_settings (key)"
	if err := gdb.Exec(idx).Error; err != nil {
		return fmt.Errorf("platform_settings unique index: %w", err)
	}
	return nil
}
