package recon_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
)

const (
	migrationFile = "migrations/recon/00001_recon_schema.sql"
	auditBegin    = `-- BEGIN audit.SQL("recon")` + "\n"
	auditEnd      = `-- END audit.SQL("recon")` + "\n"
)

// TestMigrationAuditBlockIsCurrent fails if the audit log fragment pasted
// into the recon migration differs from what audit.SQL("recon") renders now.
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
	want, err := audit.SQL("recon")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(block, want) {
		t.Fatalf("the audit block in %s differs from audit.SQL(\"recon\")", migrationFile)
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
	for _, want := range []string{"-- +goose Up", "current_user <> 'mizan_recon_owner'", "-- +goose Down", "DROP SCHEMA recon CASCADE"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("migration lacks %q", want)
		}
	}
}

// TestSuspenseMigrationShape checks the suspense migration's owner guard,
// its maker-checker constraint and its Down section.
func TestSuspenseMigrationShape(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "migrations/recon/00002_suspense.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-- +goose Up", "current_user <> 'mizan_recon_owner'", "decided_by <> proposed_by",
		"-- +goose Down", "DROP TABLE recon.suspense_items"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("migration lacks %q", want)
		}
	}
}
