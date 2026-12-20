package store_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
)

const (
	migrationFile = "migrations/customers/00001_customers_schema.sql"
	auditBegin    = `-- BEGIN audit.SQL("customers")` + "\n"
	auditEnd      = `-- END audit.SQL("customers")` + "\n"
)

// TestMigrationAuditBlockIsCurrent fails if the audit log fragment pasted
// into the customers migration differs from what audit.SQL("customers")
// renders now. A merged migration is never edited: if the audit package
// changes, the customers schema gets a new migration that brings its audit
// log in line, and this test is pointed at the combined result.
func TestMigrationAuditBlockIsCurrent(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(customerstest.RepoRoot(t), migrationFile))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	start := strings.Index(s, auditBegin)
	end := strings.Index(s, auditEnd)
	if start < 0 || end < start || strings.Count(s, auditBegin) != 1 {
		t.Fatalf("%s: want exactly one %q ... %q block", migrationFile, strings.TrimSpace(auditBegin), strings.TrimSpace(auditEnd))
	}
	block := s[start+len(auditBegin) : end]
	want, err := audit.SQL("customers")
	if err != nil {
		t.Fatal(err)
	}
	// The block is a few lines of provenance comment, then the fragment
	// verbatim.
	if !strings.HasSuffix(block, want) {
		t.Fatalf("the audit block in %s differs from audit.SQL(\"customers\"); render it again (and add a migration if this one is merged)", migrationFile)
	}
	for _, line := range strings.Split(strings.TrimSuffix(block[:len(block)-len(want)], "\n"), "\n") {
		if !strings.HasPrefix(line, "--") {
			t.Fatalf("non-comment line before the rendered fragment: %q", line)
		}
	}
}

// TestMigrationHasGuardAndDown checks the shape every service migration
// shares with the ledger's (migrations/README.md).
func TestMigrationHasGuardAndDown(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(customerstest.RepoRoot(t), migrationFile))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	up := strings.Index(s, "-- +goose Up")
	guard := strings.Index(s, "IF current_user <> 'mizan_customers_owner'")
	create := strings.Index(s, "CREATE SCHEMA customers")
	down := strings.Index(s, "-- +goose Down")
	if up < 0 || guard < up || create < guard || down < create {
		t.Fatalf("want goose Up, then the owner guard, then CREATE SCHEMA, then goose Down")
	}
	if !strings.Contains(s[down:], "DROP SCHEMA customers CASCADE") || !strings.Contains(s[down:], "REVOKE CONNECT") {
		t.Fatal("Down must revoke CONNECT and drop the schema")
	}
}
