package store_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

const (
	migrationFile = "migrations/cards/00001_cards_schema.sql"
	tokensBegin   = `-- BEGIN tokens.SQL("cards")` + "\n"
	tokensEnd     = `-- END tokens.SQL("cards")` + "\n"
)

func migration(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", migrationFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestMigrationTokensBlockIsCurrent fails if the card token vault fragment
// in the cards migration differs from what tokens.SQL("cards") renders now.
// A merged migration is never edited: a change to the tokens package needs
// a new cards migration.
func TestMigrationTokensBlockIsCurrent(t *testing.T) {
	s := migration(t)
	start, end := strings.Index(s, tokensBegin), strings.Index(s, tokensEnd)
	if start < 0 || end < start || strings.Count(s, tokensBegin) != 1 {
		t.Fatalf("want exactly one %q ... %q block", strings.TrimSpace(tokensBegin), strings.TrimSpace(tokensEnd))
	}
	block := s[start+len(tokensBegin) : end]
	want, err := tokens.SQL("cards")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(block, want) {
		t.Fatal(`the tokens block differs from tokens.SQL("cards"); render it again (and add a migration if this one is merged)`)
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
	guard := strings.Index(s, "IF current_user <> 'mizan_cards_owner'")
	create := strings.Index(s, "CREATE SCHEMA cards")
	down := strings.Index(s, "-- +goose Down")
	if up < 0 || guard < up || create < guard || down < create {
		t.Fatal("want goose Up, then the owner guard, then CREATE SCHEMA, then goose Down")
	}
	if !strings.Contains(s[down:], "DROP SCHEMA cards CASCADE") || !strings.Contains(s[down:], "REVOKE CONNECT") {
		t.Fatal("Down must revoke CONNECT and drop the schema")
	}
}

// TestMigrationOutboxBlockIsCurrent fails if the outbox fragment in cards
// migration 00002 differs from what outbox.SQL("cards") renders now.
func TestMigrationOutboxBlockIsCurrent(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "migrations/cards/00002_outbox.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.CheckBlock(string(b), store.Schema); err != nil {
		t.Fatal(err)
	}
}
