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

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/component/repository"
)

// Save 的去重读必须与锁持有在同一事务、同一连接上。Save 先 LockLatest
// （SELECT ... FOR UPDATE）再读上一版做 dedup 比对；若这次读走 r.db 而非 tx，
// PostgreSQL 下它是第二个连接——连接池上限为 1 时，事务握着唯一连接等这次读，
// 这次读等事务释放连接，Save 永远不返回。
//
// sqlite 单连接语义测不出这个差异，所以钉在 PG 上。需要
// COMPONENT_ENV_CONFIG_TEST_DSN；未设置则跳过。
func TestSave_DedupReadStaysInTransaction_OnPostgres(t *testing.T) {
	dsn := os.Getenv("COMPONENT_ENV_CONFIG_TEST_DSN")
	if dsn == "" {
		t.Skip("COMPONENT_ENV_CONFIG_TEST_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("unwrap db: %v", err)
	}
	// One connection in the pool: any read issued outside the open transaction
	// has no connection to run on and blocks forever.
	sqlDB.SetMaxOpenConns(1)

	if err := db.AutoMigrate(&models.ComponentEnvConfig{}, &models.ComponentChartValues{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	svc := NewEnvConfigService(repository.NewEnvConfigRepository(db), repository.NewChartValuesRepository(db))
	cid, eid := uuid.New(), uuid.New()
	body := json.RawMessage(`{"image":{"tag":"1.0"}}`)

	if _, err := svc.Save(cid, eid, body, nil, "first", nil); err != nil {
		t.Fatalf("first save: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		// Second save takes the dedup path: latest > 0, so Save reads the
		// previous row while the row lock is still held.
		_, err := svc.Save(cid, eid, body, nil, "second", nil)
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dedup save: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("dedup save did not return within 10s: the previous-row read is not using the transaction's connection")
	}
}
