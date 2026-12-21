package eod_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
)

const (
	migrationFile = "migrations/eod/00001_eod_schema.sql"
	auditBegin    = `-- BEGIN audit.SQL("eod")` + "\n"
	auditEnd      = `-- END audit.SQL("eod")` + "\n"
)

// TestMigrationAuditBlockIsCurrent fails if the audit log fragment pasted
// into the eod migration differs from what audit.SQL("eod") renders now.
func TestMigrationAuditBlockIsCurrent(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), migrationFile))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	start, end := strings.Index(s, auditBegin), strings.Index(s, auditEnd)
	if start < 0 || end < start || strings.Count(s, auditBegin) != 1 {
		t.Fatalf("%s: want exactly one audit block", migrationFile)
	}
	block := s[start+len(auditBegin) : end]
	want, err := audit.SQL("eod")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(block, want) {
		t.Fatalf("the audit block in %s differs from audit.SQL(\"eod\")", migrationFile)
	}
	for _, line := range strings.Split(strings.TrimSuffix(block[:len(block)-len(want)], "\n"), "\n") {
		if !strings.HasPrefix(line, "--") {
			t.Fatalf("non-comment line before the rendered fragment: %q", line)
		}
	}
}

// TestMigrationShape checks the owner guard and the Down section.
func TestMigrationShape(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), migrationFile))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{"-- +goose Up", "current_user <> 'mizan_eod_owner'", "-- +goose Down", "DROP SCHEMA eod CASCADE"} {
		if !strings.Contains(s, want) {
			t.Errorf("migration lacks %q", want)
		}
	}
}
