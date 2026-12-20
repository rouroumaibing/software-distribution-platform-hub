package service

import (
	"context"
	"errors"
	"testing"

	"github.com/rouroumaibing/software-distribution-platform-hub/internal/keycloak"
)

type fakeProfileDirectory struct {
	gotID    string
	gotIn    keycloak.UserPatch
	calls    int
	failWith error
}

func (f *fakeProfileDirectory) UpdateUserProfile(_ context.Context, id string, in keycloak.UserPatch) error {
	f.calls++
	f.gotID = id
	f.gotIn = in
	return f.failWith
}

func TestProfileUpdate_SplitsNameAndWritesToSubject(t *testing.T) {
	dir := &fakeProfileDirectory{}
	svc := NewProfileService(dir)

	err := svc.Update("sub-123", ProfileUpdateInput{Name: "  张 三  ", Email: " zhang@corp.com "})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if dir.calls != 1 {
		t.Fatalf("expected exactly one directory write, got %d", dir.calls)
	}
	if dir.gotID != "sub-123" {
		t.Fatalf("write must target token sub, got %q", dir.gotID)
	}
	if *dir.gotIn.FirstName != "张" || *dir.gotIn.LastName != "三" {
		t.Fatalf("name split wrong: first=%q last=%q", *dir.gotIn.FirstName, *dir.gotIn.LastName)
	}
	if *dir.gotIn.Email != "zhang@corp.com" {
		t.Fatalf("email not trimmed: %q", *dir.gotIn.Email)
	}
}

func TestProfileUpdate_RejectsBadInputBeforeTouchingKeycloak(t *testing.T) {
	dir := &fakeProfileDirectory{}
	svc := NewProfileService(dir)

	cases := []struct {
		name string
		sub  string
		in   ProfileUpdateInput
	}{
		{"missing subject", "", ProfileUpdateInput{Name: "a", Email: "a@b.c"}},
		{"empty name", "s", ProfileUpdateInput{Name: "   ", Email: "a@b.c"}},
		{"empty email", "s", ProfileUpdateInput{Name: "a", Email: ""}},
		{"email without @", "s", ProfileUpdateInput{Name: "a", Email: "abc"}},
		{"email starts with @", "s", ProfileUpdateInput{Name: "a", Email: "@b.c"}},
		{"email ends with @", "s", ProfileUpdateInput{Name: "a", Email: "a@"}},
	}
	for _, tc := range cases {
		if err := svc.Update(tc.sub, tc.in); err == nil {
			t.Fatalf("%s: expected validation error", tc.name)
		}
	}
	if dir.calls != 0 {
		t.Fatalf("validation must fail before any Keycloak call, got %d calls", dir.calls)
	}
}

func TestProfileUpdate_MapsKeycloakSentinels(t *testing.T) {
	dir := &fakeProfileDirectory{}
	svc := NewProfileService(dir)
	in := ProfileUpdateInput{Name: "a", Email: "a@b.c"}

	dir.failWith = keycloak.ErrNotFound
	if err := svc.Update("s", in); err == nil {
		t.Fatalf("ErrNotFound must surface as an error")
	}
	dir.failWith = keycloak.ErrConflict
	if err := svc.Update("s", in); err == nil {
		t.Fatalf("ErrConflict must surface as an error")
	}
	dir.failWith = errors.New("dial tcp: connection refused")
	if err := svc.Update("s", in); err == nil {
		t.Fatalf("transport error must surface as 502-class error")
	}
}

func TestSplitDisplayName(t *testing.T) {
	cases := []struct{ in, first, last string }{
		{"", "", ""},
		{"Ada", "Ada", "Ada"},
		{"张三", "张三", "张三"},
		{"张 三", "张", "三"},
		{"Ada Lovelace", "Ada", "Lovelace"},
		{"  Jean-Luc  Picard ", "Jean-Luc", "Picard"},
	}
	for _, tc := range cases {
		f, l := splitDisplayName(tc.in)
		if f != tc.first || l != tc.last {
			t.Fatalf("splitDisplayName(%q) = (%q,%q), want (%q,%q)", tc.in, f, l, tc.first, tc.last)
		}
	}
}
