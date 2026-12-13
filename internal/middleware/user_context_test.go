package middleware

import (
	"errors"
	"testing"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/permission/service"
)

// stubOrgSource returns canned rows or a canned error for resolve tests.
type stubOrgSource struct {
	rows []OrgMembership
	err  error
}

func (s stubOrgSource) ResolveForSubjects(subjectIDs []string) ([]OrgMembership, error) {
	return s.rows, s.err
}

func orgClaims() keycloakClaims {
	return keycloakClaims{
		Subject:   "sub-1",
		Groups:    []string{"/admin", "/team-x"},
		OrgAdmins: []string{"legacy-attr"},
	}
}

func TestResolveOrgDimensions_FromSource(t *testing.T) {
	src := stubOrgSource{rows: []OrgMembership{
		{OrgSlug: "default", Role: "admin"},
		{OrgSlug: "acme", Role: "member"},
	}}
	orgs, admins := resolveOrgDimensions(src, orgClaims())
	if len(orgs) != 2 || orgs[0] != "default" || orgs[1] != "acme" {
		t.Fatalf("orgs = %v, want [default acme]", orgs)
	}
	if len(admins) != 1 || admins[0] != "default" {
		t.Fatalf("orgAdmins = %v, want [default]", admins)
	}
}

func TestResolveOrgDimensions_Dedupes(t *testing.T) {
	// user sub 与其组路径解析到同一组织时去重。
	src := stubOrgSource{rows: []OrgMembership{
		{OrgSlug: "default", Role: "member"},
		{OrgSlug: "default", Role: "admin"},
	}}
	orgs, admins := resolveOrgDimensions(src, orgClaims())
	if len(orgs) != 1 || orgs[0] != "default" {
		t.Fatalf("orgs = %v, want [default] (deduped)", orgs)
	}
	// 首次出现的 role=member 决定 admin 维度不包含它（dedupe 语义：按首行）。
	if len(admins) != 0 {
		t.Fatalf("orgAdmins = %v, want none", admins)
	}
}

func TestResolveOrgDimensions_ErrorFallsBackToToken(t *testing.T) {
	src := stubOrgSource{err: errors.New("db down")}
	claims := orgClaims()
	orgs, admins := resolveOrgDimensions(src, claims)
	// 回落 = 旧行为：顶层组解析为 org 别名，orgAdmins 用 token claim。
	if len(orgs) != 2 || orgs[0] != "admin" || orgs[1] != "team-x" {
		t.Fatalf("fallback orgs = %v, want [admin team-x]", orgs)
	}
	if len(admins) != 1 || admins[0] != "legacy-attr" {
		t.Fatalf("fallback orgAdmins = %v, want [legacy-attr]", admins)
	}
}

func TestResolveOrgDimensions_NilSourceKeepsLegacy(t *testing.T) {
	claims := orgClaims()
	orgs, admins := resolveOrgDimensions(nil, claims)
	if got := service.OrgsFromGroups(claims.Groups); len(orgs) != len(got) {
		t.Fatalf("nil source orgs = %v, want %v", orgs, got)
	}
	if len(admins) != 1 || admins[0] != "legacy-attr" {
		t.Fatalf("nil source orgAdmins = %v, want [legacy-attr]", admins)
	}
}
