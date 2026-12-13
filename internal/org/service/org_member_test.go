package service

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/models"
	"github.com/rouroumaibing/software-distribution-platform-hub/internal/org/repository"
)

// stubMemberStore records upserts so Bind assertions can verify what actually
// reached persistence.
type stubMemberStore struct {
	upserted []*models.OrgMember
	deleted  []uuid.UUID
}

func (s *stubMemberStore) Upsert(m *models.OrgMember) error {
	s.upserted = append(s.upserted, m)
	return nil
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
