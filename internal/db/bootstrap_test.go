package db

import (
	"fmt"
	"testing"
)

func TestQuoteIdent(t *testing.T) {
	cases := map[string]string{
		"CMDB":     `"CMDB"`,
		"cmdb":     `"cmdb"`,
		`we"ird`:   `"we""ird"`,
		"":         `""`,
		"sdp 2026": `"sdp 2026"`,
	}
	for in, want := range cases {
		if got := quoteIdent(in); got != want {
			t.Errorf("quoteIdent(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsMissingDatabaseError(t *testing.T) {
	plain := fmt.Errorf("failed to connect: FATAL: database \"X\" does not exist (SQLSTATE 3D000)")
	if !isMissingDatabaseError(plain) {
		t.Error("SQLSTATE 3D000 text should match")
	}
	other := fmt.Errorf("connection refused (SQLSTATE 08001)")
	if isMissingDatabaseError(other) {
		t.Error("non-3D000 SQLSTATE should not match")
	}
	if isMissingDatabaseError(nil) {
		t.Error("nil error should not match")
	}
}

func TestIsDuplicateDatabaseError(t *testing.T) {
	plain := fmt.Errorf(`create database "X": ERROR: database "X" already exists (SQLSTATE 42P04)`)
	if !isDuplicateDatabaseError(plain) {
		t.Error("SQLSTATE 42P04 text should match")
	}
	other := fmt.Errorf("connection refused (SQLSTATE 08001)")
	if isDuplicateDatabaseError(other) {
		t.Error("non-42P04 SQLSTATE should not match")
	}
	if isDuplicateDatabaseError(nil) {
		t.Error("nil error should not match")
	}
}
