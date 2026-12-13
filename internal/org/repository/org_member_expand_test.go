package repository

import (
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
)

// orgIDPtr is a small helper for building explicit-org rows in tests.
func orgIDPtr(id uuid.UUID) *uuid.UUID { return &id }

func TestExpandAllOrgScope_SynthesizesEveryOrgFirst(t *testing.T) {
	// all-org 行展开为每个现有组织一行、置于显式行之前：中间件按 slug 去重
	// 取首条，scope 的 admin 角色因此压过同组织显式 member 行。
	explicitID := uuid.New()
	rows := []OrgMembershipRow{
		{OrgMember: models.OrgMember{Role: "admin", OrgID: nil}},                                    // all-org admin
		{OrgMember: models.OrgMember{Role: "member", OrgID: orgIDPtr(explicitID)}, OrgSlug: "beta"}, // 显式 member
	}
	got := expandAllOrgScope(rows, []string{"alpha", "beta", "gamma"})

	if len(got) != 4 {
		t.Fatalf("展开后行数 = %d, want 4 (3 合成 + 1 显式)", len(got))
	}
	for i, slug := range []string{"alpha", "beta", "gamma"} {
		if got[i].OrgSlug != slug || got[i].Role != "admin" {
			t.Fatalf("合成行 %d = (%s,%s), want (%s,admin)", i, got[i].OrgSlug, got[i].Role, slug)
		}
		if got[i].OrgID != nil {
			t.Fatalf("合成行 %d 的 OrgID 应为 nil（通配，不指向具体组织）", i)
		}
	}
	if got[3].OrgSlug != "beta" || got[3].Role != "member" {
		t.Fatalf("显式行应原样保留在尾部: %+v", got[3])
	}
}

func TestExpandAllOrgScope_NoAllRow_ReturnsInput(t *testing.T) {
	id := uuid.New()
	rows := []OrgMembershipRow{
		{OrgMember: models.OrgMember{Role: "member", OrgID: orgIDPtr(id)}, OrgSlug: "alpha"},
	}
	got := expandAllOrgScope(rows, []string{"alpha", "beta"})
	if len(got) != 1 || got[0].OrgSlug != "alpha" {
		t.Fatalf("无 all-org 行时输出 = %+v, want 原样返回", got)
	}
}

func TestExpandAllOrgScope_MemberScopeRolePropagates(t *testing.T) {
	// all-org 行的 role 原样进入合成行（当前种子只用 admin，但展开不写死角色）。
	rows := []OrgMembershipRow{{OrgMember: models.OrgMember{Role: "member", OrgID: nil}}}
	got := expandAllOrgScope(rows, []string{"alpha"})
	if len(got) != 1 || got[0].Role != "member" || got[0].OrgSlug != "alpha" {
		t.Fatalf("member 作用域展开 = %+v, want (alpha,member)", got)
	}
}
