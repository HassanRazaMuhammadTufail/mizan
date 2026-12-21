package store_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// TestMigrationOutboxBlockIsCurrent fails if the outbox fragment in ledger
// migration 00006 differs from what outbox.SQL("ledger") renders now. A
// merged migration is never edited: a change to the outbox package needs a
// new ledger migration.
func TestMigrationOutboxBlockIsCurrent(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "migrations/ledger/00006_shared_outbox.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.CheckBlock(string(b), store.Schema); err != nil {
		t.Fatal(err)
	}
}
