package service

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/target/repository"
)

// 测试策略与仓库既有 dryrun 惯例一致：gorm Open 带 DryRun + DisableAutomaticPing
// （不实际建库），验证服务层守卫与错误映射；消费/反查的 SQL 语义（条件
// UPDATE、TTL 判定、按 cluster-id upsert）由 RunnerInstanceRepository 的
// WHERE 构造保证并随真集群 E2E 回归（RUNNER-IDENTITY-1N-2026-12-16）。

func newTestTargetService(t *testing.T) *TargetService {
	t.Helper()
	gdb, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=127.0.0.1 user=x dbname=x"}), &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
	})
	if err != nil {
		t.Fatalf("open dry-run gorm: %v", err)
	}
	return NewTargetService(repository.NewTargetRepository(gdb))
}

func TestConsumeEnrollTokenEmptyToken(t *testing.T) {
	svc := newTestTargetService(t)
	if _, _, _, err := svc.ConsumeEnrollToken("", "tg-a", "cluster-a"); !errors.Is(err, ErrEnrollTokenInvalid) {
		t.Fatalf("empty token: want ErrEnrollTokenInvalid, got %v", err)
	}
}

func TestConsumeEnrollTokenEmptyClusterIDRejected(t *testing.T) {
	// cluster-id 是实例身份（RUNNER-IDENTITY-1N-2026-12-16 §3）：缺失或超长
	// 一律拒绝，杜绝凭据在 hub 侧凭空生成实例行。
	svc := newTestTargetService(t)
	if _, _, _, err := svc.ConsumeEnrollToken("some-token", "tg-a", ""); !errors.Is(err, ErrEnrollTokenInvalid) {
		t.Fatalf("empty cluster id: want ErrEnrollTokenInvalid, got %v", err)
	}
	long := make([]byte, 65)
	for i := range long {
		long[i] = 'a'
	}
	if _, _, _, err := svc.ConsumeEnrollToken("some-token", "tg-a", string(long)); !errors.Is(err, ErrEnrollTokenInvalid) {
		t.Fatalf("oversized cluster id: want ErrEnrollTokenInvalid, got %v", err)
	}
}

func TestConsumeEnrollTokenUnknownOrExpiredToken(t *testing.T) {
	// dry-run 下 SELECT 无命中 ⇒ token 未知 / 过期 / 已 revoke / 名字断言
	// 不匹配统一走该路径：确认映射为 ErrEnrollTokenInvalid（gateway 据此只
	// 回 401，不泄漏失败原因）。1:N 下同一 TTL 窗口内多次消费是合法路径，
	// 由真集群 E2E 覆盖。
	svc := newTestTargetService(t)
	if _, _, _, err := svc.ConsumeEnrollToken("some-token", "tg-a", "cluster-a"); !errors.Is(err, ErrEnrollTokenInvalid) {
		t.Fatalf("unconsumable token: want ErrEnrollTokenInvalid, got %v", err)
	}
}

func TestGetInstanceByCredentialGraceEmptyRejected(t *testing.T) {
	svc := newTestTargetService(t)
	if _, _, _, err := svc.GetInstanceByCredentialGrace(""); !errors.Is(err, ErrEnrollTokenInvalid) {
		t.Fatalf("empty credential: want ErrEnrollTokenInvalid, got %v", err)
	}
}

func TestNewRunnerCredentialShape(t *testing.T) {
	a, err := newRunnerCredential()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	b, err := newRunnerCredential()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if len(a) != 64 || len(b) != 64 {
		t.Fatalf("credential length = %d/%d, want 64 hex chars", len(a), len(b))
	}
	if a == b {
		t.Fatal("two minted credentials identical")
	}
}

func TestCredentialFingerprintContract(t *testing.T) {
	// 指纹算法是 wire 契约的一半：hub 发帧时计算、runner ack 原样回显。
	// 16 位 hex 前缀、确定性、不同凭据不同指纹——任一破坏都是断链级协议变更。
	fp := CredentialFingerprint("cred-a")
	if len(fp) != 16 {
		t.Fatalf("fingerprint length = %d, want 16", len(fp))
	}
	for _, c := range fp {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			t.Fatalf("fingerprint %q contains non-hex char %q", fp, c)
		}
	}
	if fp != CredentialFingerprint("cred-a") {
		t.Fatal("fingerprint not deterministic")
	}
	if fp == CredentialFingerprint("cred-b") {
		t.Fatal("distinct credentials share a fingerprint prefix")
	}
}

func TestRotateInstanceCredentialRepoFailureSurfaces(t *testing.T) {
	// dry-run 下事务内 First 无行可读：轮换必须把 repo 失败原样上抛，
	// 且不产出新凭据/指纹（调用方据此跳过发帧，宽限列保持原状）。
	svc := newTestTargetService(t)
	cred, fp, err := svc.RotateInstanceCredential(uuidMustParse("00000000-0000-0000-0000-000000000001"))
	if err == nil {
		t.Fatal("dry-run rotate: want repo error, got nil")
	}
	if cred != "" || fp != "" {
		t.Fatalf("failed rotation returned values: cred=%q fp=%q", cred, fp)
	}
}

// uuidMustParse keeps the test table compact; an invalid literal is a test bug.
func uuidMustParse(s string) uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil {
		panic(err)
	}
	return id
}
