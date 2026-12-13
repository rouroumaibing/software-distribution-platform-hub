package service

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/common"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/repository"
)

// stubMemberStore records upserts so Bind assertions can verify what actually
// reached persistence.
type stubMemberStore struct {
	upserted []*models.OrgMember
	deleted  []uuid.UUID
	rows     map[uuid.UUID]*repository.OrgMembershipRow // GetByID 的固定返回
}

func (s *stubMemberStore) Upsert(m *models.OrgMember) error {
	s.upserted = append(s.upserted, m)
	return nil
}

func (s *stubMemberStore) GetByID(id uuid.UUID) (*repository.OrgMembershipRow, error) {
	if s.rows == nil {
		return nil, nil
	}
	return s.rows[id], nil
}
func (s *stubMemberStore) ListByOrg(uuid.UUID) ([]repository.OrgMembershipRow, error) {
	return nil, nil
}
func (s *stubMemberStore) ListBySubject(string, string) ([]repository.OrgMembershipRow, error) {
	return nil, nil
}
func (s *stubMemberStore) ListAll() ([]repository.OrgMembershipRow, error) { return nil, nil }
func (s *stubMemberStore) Delete(id uuid.UUID) error {
	s.deleted = append(s.deleted, id)
	return nil
}

// stubOrgLookup satisfies OrgLookup; exists=false simulates a missing org.
type stubOrgLookup struct{ exists bool }

func (s *stubOrgLookup) GetByID(id uuid.UUID) (*models.Org, error) {
	if !s.exists {
		return nil, errInvalidMemberField("orgId", "not found (stub)")
	}
	return &models.Org{Name: "Default", Slug: "default"}, nil
}

func TestOrgMemberBind_Validation(t *testing.T) {
	orgID := uuid.New()
	store := &stubMemberStore{}
	svc := NewOrgMemberService(store, &stubOrgLookup{exists: true})

	// 非法 subjectType 拒绝且不落库。
	for _, bad := range []struct{ subjectType, subjectID, role string }{
		{"service", "abc", ""},
		{"user", "", ""},
		{"user", "u-1", "owner"},
	} {
		if _, err := svc.Bind(&BindParams{OrgID: orgID, SubjectType: bad.subjectType, SubjectID: bad.subjectID, Role: bad.role}); err == nil {
			t.Fatalf("Bind(%+v) 应报错", bad)
		}
	}
	if len(store.upserted) != 0 {
		t.Fatalf("校验失败却落库了 %d 行", len(store.upserted))
	}

	// 合法绑定：role 缺省落 member。
	m, err := svc.Bind(&BindParams{OrgID: orgID, SubjectType: models.OrgSubjectUser, SubjectID: "sub-1"})
	if err != nil {
		t.Fatalf("合法绑定失败: %v", err)
	}
	if m.Role != models.OrgMemberRoleMember {
		t.Fatalf("role 缺省 = %q, want member", m.Role)
	}
	// admin 角色合法。
	if _, err := svc.Bind(&BindParams{OrgID: orgID, SubjectType: models.OrgSubjectGroup, SubjectID: "/team-x", Role: models.OrgMemberRoleAdmin}); err != nil {
		t.Fatalf("group admin 绑定失败: %v", err)
	}
	if len(store.upserted) != 2 {
		t.Fatalf("落库行数 = %d, want 2", len(store.upserted))
	}
}

func TestOrgMemberBind_OrgMustExist(t *testing.T) {
	store := &stubMemberStore{}
	svc := NewOrgMemberService(store, &stubOrgLookup{exists: false})

	_, err := svc.Bind(&BindParams{OrgID: uuid.New(), SubjectType: models.OrgSubjectUser, SubjectID: "sub-1"})
	if err == nil {
		t.Fatal("org 不存在应报错")
	}
	if len(store.upserted) != 0 {
		t.Fatalf("org 不存在却落库了")
	}
	if !strings.Contains(err.Error(), "orgId") && !strings.Contains(err.Error(), "not found") {
		t.Fatalf("错误信息应指明 org 问题: %v", err)
	}
}

func TestOrgMemberUnbind_DefaultAdminMembership(t *testing.T) {
	// bootstrap 归属（group /admin → default org，role admin）不可解绑：
	// 解绑会让 admin 在默认组织失去管理员身份，与默认组织/组/绑定同一公理。
	defaultOrgID := uuid.New()
	anchorID := uuid.New()
	anchor := &repository.OrgMembershipRow{
		OrgMember: models.OrgMember{
			Base:        common.Base{ID: anchorID},
			SubjectType: models.OrgSubjectGroup,
			SubjectID:   "/admin",
			OrgID:       &defaultOrgID,
			Role:        models.OrgMemberRoleAdmin,
		},
		OrgSlug: "default",
	}
	store := &stubMemberStore{rows: map[uuid.UUID]*repository.OrgMembershipRow{anchorID: anchor}}
	svc := NewOrgMemberService(store, &stubOrgLookup{exists: true})

	err := svc.Unbind(anchorID)
	if err == nil {
		t.Fatal("默认管理员归属解绑应报错")
	}
	ae, ok := err.(*common.APIError)
	if !ok || ae.Code != http.StatusForbidden {
		t.Fatalf("应返回 403，实际 %v", err)
	}
	if ae.ErrorCode != "ERR.03403003" {
		t.Fatalf("错误码 = %q, want ERR.03403003", ae.ErrorCode)
	}
	if len(store.deleted) != 0 {
		t.Fatalf("被保护归属却下发了删除: %v", store.deleted)
	}
}

func TestOrgMemberUnbind_OrdinaryMembership(t *testing.T) {
	// 三条判定维度任一不满足即非锚点，放行解绑；查不到的行也按幂等放行。
	ordinaryID := uuid.New()
	otherOrgID := uuid.New()
	store := &stubMemberStore{rows: map[uuid.UUID]*repository.OrgMembershipRow{
		ordinaryID: {
			OrgMember: models.OrgMember{
				Base:        common.Base{ID: ordinaryID},
				SubjectType: models.OrgSubjectGroup,
				SubjectID:   "/admin",
				OrgID:       &otherOrgID,
				Role:        models.OrgMemberRoleAdmin,
			},
			OrgSlug: "rnd-center", // 非 default 组织
		},
	}}
	svc := NewOrgMemberService(store, &stubOrgLookup{exists: true})

	if err := svc.Unbind(ordinaryID); err != nil {
		t.Fatalf("普通归属应放行: %v", err)
	}
	missing := uuid.New()
	if err := svc.Unbind(missing); err != nil {
		t.Fatalf("不存在的归属应幂等放行: %v", err)
	}
	if len(store.deleted) != 2 {
		t.Fatalf("删除行数 = %d, want 2", len(store.deleted))
	}
}

func TestOrgMemberUnbind_AllOrgScopeAnchor(t *testing.T) {
	// all-org 作用域锚点（org_id NULL，group /admin，role admin）同样不可解绑：
	// 它是 admin「全部组织」管理员身份的载体，解绑即失去全部组织权限。
	allID := uuid.New()
	all := &repository.OrgMembershipRow{
		OrgMember: models.OrgMember{
			Base:        common.Base{ID: allID},
			SubjectType: models.OrgSubjectGroup,
			SubjectID:   "/admin",
			OrgID:       nil,
			Role:        models.OrgMemberRoleAdmin,
		},
	}
	store := &stubMemberStore{rows: map[uuid.UUID]*repository.OrgMembershipRow{allID: all}}
	svc := NewOrgMemberService(store, &stubOrgLookup{exists: true})

	err := svc.Unbind(allID)
	if err == nil {
		t.Fatal("all-org 锚点解绑应报错")
	}
	ae, ok := err.(*common.APIError)
	if !ok || ae.Code != http.StatusForbidden || ae.ErrorCode != "ERR.03403003" {
		t.Fatalf("应返回 403 / ERR.03403003，实际 %v", err)
	}
	if len(store.deleted) != 0 {
		t.Fatalf("all-org 锚点却下发了删除: %v", store.deleted)
	}
}

func TestOrgMemberUnbind_AllOrgScopeOfOtherSubject(t *testing.T) {
	// 非 /admin 主体的 all-org 行不受锚点保护（当前 Bind 也不会产生它，但
	// 保护面必须精确：锚点只属于 bootstrap admin 组）。
	otherID := uuid.New()
	row := &repository.OrgMembershipRow{
		OrgMember: models.OrgMember{
			Base:        common.Base{ID: otherID},
			SubjectType: models.OrgSubjectGroup,
			SubjectID:   "/team-x",
			OrgID:       nil,
			Role:        models.OrgMemberRoleMember,
		},
	}
	store := &stubMemberStore{rows: map[uuid.UUID]*repository.OrgMembershipRow{otherID: row}}
	svc := NewOrgMemberService(store, &stubOrgLookup{exists: true})

	if err := svc.Unbind(otherID); err != nil {
		t.Fatalf("非锚点的 all-org 行应放行解绑: %v", err)
	}
	if len(store.deleted) != 1 {
		t.Fatalf("删除行数 = %d, want 1", len(store.deleted))
	}
}
