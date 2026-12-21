package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// TestMigrationOutboxBlockIsCurrent fails if the outbox fragment in customers
// migration 00006 differs from what outbox.SQL("customers") renders now. A
// merged migration is never edited: a change to the outbox package needs a
// new customers migration.
func TestMigrationOutboxBlockIsCurrent(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(customerstest.RepoRoot(t), "migrations/customers/00006_outbox.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.CheckBlock(string(b), Schema); err != nil {
		t.Fatal(err)
	}
}

// TestEmitCommitsAndRollsBackWithTheChange: an event written through emit
// lives and dies with the transaction of the change; its producer is
// "customers" whoever called, and the caller's identity is back in place
// afterwards, so the audit rows that follow still name the caller.
func TestEmitCommitsAndRollsBackWithTheChange(t *testing.T) {
	d := customerstest.New(t)
	ctx := context.Background()
	s, err := New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	caller := db.Identity{Service: "onboarding", Actor: "system:onboarding"}
	count := func() (n int) {
		if err := d.Super.QueryRow(ctx, "SELECT count(*) FROM customers.outbox").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Any message type will do: emit does not look inside.
	payload := &emptypb.Empty{}

	boom := errors.New("the change failed after its event")
	cid := uuid.New()
	err = s.run(ctx, caller, func(tx pgx.Tx, _ *sqlcgen.Queries) error {
		if err := emit(ctx, tx, cid, TypeCustomerCreated, payload); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) || count() != 0 {
		t.Fatalf("rolled back: err %v, %d outbox rows", err, count())
	}

	var service string
	err = s.run(ctx, caller, func(tx pgx.Tx, _ *sqlcgen.Queries) error {
		if err := emit(ctx, tx, cid, TypeCustomerCreated, payload); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT current_setting('mizan.service')`).Scan(&service)
	})
	if err != nil || count() != 1 || service != caller.Service {
		t.Fatalf("committed: err %v, %d outbox rows, service after emit %q", err, count(), service)
	}
	var producer, topic, aggregate, typ string
	var seq int64
	if err := d.Super.QueryRow(ctx, "SELECT producer, topic, aggregate_id, event_type, sequence FROM customers.outbox").
		Scan(&producer, &topic, &aggregate, &typ, &seq); err != nil {
		t.Fatal(err)
	}
	if producer != "customers" || topic != Topic || aggregate != cid.String() || typ != TypeCustomerCreated || seq != 1 {
		t.Fatalf("row: %s %s %s %s %d", producer, topic, aggregate, typ, seq)
	}
}
