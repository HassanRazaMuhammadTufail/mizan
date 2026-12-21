package store_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
)

const migrationFile = "migrations/aml/00001_aml_schema.sql"

func migration(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(amltest.RepoRoot(t), migrationFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestMigrationInboxBlockIsCurrent: the pasted inbox fragment is exactly
// what inbox.SQL("aml") renders now.
func TestMigrationInboxBlockIsCurrent(t *testing.T) {
	if err := inbox.CheckBlock(migration(t), "aml"); err != nil {
		t.Fatal(err)
	}
}

// TestMigrationAuditBlockIsCurrent: the same for audit.SQL("aml").
func TestMigrationAuditBlockIsCurrent(t *testing.T) {
	s := migration(t)
	begin, end := `-- BEGIN audit.SQL("aml")`+"\n", `-- END audit.SQL("aml")`+"\n"
	start, stop := strings.Index(s, begin), strings.Index(s, end)
	if start < 0 || stop < start || strings.Count(s, begin) != 1 || strings.Count(s, end) != 1 {
		t.Fatalf("want exactly one %q ... %q block", strings.TrimSpace(begin), strings.TrimSpace(end))
	}
	block := s[start+len(begin) : stop]
	want, err := audit.SQL("aml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(block, want) {
		t.Fatal(`the audit block differs from audit.SQL("aml"); render it again (and add a migration if this one is merged)`)
	}
	for _, line := range strings.Split(strings.TrimSuffix(block[:len(block)-len(want)], "\n"), "\n") {
		if !strings.HasPrefix(line, "--") {
			t.Fatalf("non-comment line before the rendered fragment: %q", line)
		}
	}
}

// TestMigrationHasGuardAndDown checks the shape every service migration
// shares (migrations/README.md).
func TestMigrationHasGuardAndDown(t *testing.T) {
	s := migration(t)
	up := strings.Index(s, "-- +goose Up")
	guard := strings.Index(s, "IF current_user <> 'mizan_aml_owner'")
	create := strings.Index(s, "CREATE SCHEMA aml")
	down := strings.Index(s, "-- +goose Down")
	if up < 0 || guard < up || create < guard || down < create {
		t.Fatal("want goose Up, then the owner guard, then CREATE SCHEMA, then goose Down")
	}
	if !strings.Contains(s[down:], "DROP SCHEMA aml CASCADE") || !strings.Contains(s[down:], "REVOKE CONNECT") {
		t.Fatal("Down must revoke CONNECT and drop the schema")
	}
}
