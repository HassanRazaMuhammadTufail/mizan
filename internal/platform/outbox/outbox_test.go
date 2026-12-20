package outbox_test

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

func TestLeaseKeysAreDistinct(t *testing.T) {
	seen := map[int64]string{}
	for _, s := range []string{"ledger", "customers", "payments", "cards", "aml", "demo"} {
		k := outbox.LeaseKey(s)
		if k != outbox.LeaseKey(s) {
			t.Fatal("not deterministic")
		}
		if k < 1<<48 || k>>48 != 0x4D4F {
			t.Fatalf("%s: key %d outside the outbox range", s, k)
		}
		if o, dup := seen[k]; dup {
			t.Fatalf("%s and %s share key %d", s, o, k)
		}
		seen[k] = s
		if s != "ledger" && k == audit.LockKey(s) {
			t.Fatalf("%s: lease key equals the audit lock key", s)
		}
	}
	for _, bad := range []string{"", "Demo", "a-b", "public", "pg_catalog", "1a", "a;drop", strings.Repeat("a", 32)} {
		if _, err := outbox.SQL(bad); err == nil {
			t.Errorf("SQL(%q) accepted", bad)
		}
	}
	if _, err := outbox.SQL("ledger"); err != nil {
		t.Errorf("ledger refused: %v", err)
	}
}

func TestSQLMentionsOnlyItsSchema(t *testing.T) {
	s, err := outbox.SQL("payments")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s, "{{") || !strings.Contains(s, "payments.outbox_write(") || strings.Contains(s, "demo") {
		t.Fatal("fragment not rendered for payments")
	}
}

func TestCheckBlock(t *testing.T) {
	frag, _ := outbox.SQL("payments")
	begin, end := outbox.BlockMarkers("payments")
	good := "-- +goose Up\nCREATE SCHEMA payments;\n" + begin + "-- rendered by outbox.SQL\n" + frag + end + "-- +goose Down\n"
	if err := outbox.CheckBlock(good, "payments"); err != nil {
		t.Fatalf("good block: %v", err)
	}
	for name, m := range map[string]string{
		"missing":         "-- +goose Up\n",
		"edited":          strings.Replace(good, "outbox_sequence", "outbox_seq", 1),
		"twice":           good + begin + frag + end,
		"sql before frag": strings.Replace(good, "-- rendered by outbox.SQL\n", "SELECT 1;\n", 1),
		"other schema":    strings.ReplaceAll(good, "payments", "customers"),
	} {
		if err := outbox.CheckBlock(m, "payments"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestWriteValidatesBeforeTouchingTheDatabase(t *testing.T) {
	ctx := context.Background()
	ok := outbox.Event{Topic: "t", AggregateType: "payment", AggregateID: "p1", Type: "payment.created",
		Payload: wrapperspb.String("p1")}
	for name, c := range map[string]struct {
		schema string
		ev     func(outbox.Event) outbox.Event
	}{
		"bad schema": {"Bad", func(e outbox.Event) outbox.Event { return e }},
		"no payload": {"demo", func(e outbox.Event) outbox.Event { e.Payload = nil; return e }},
		"no topic":   {"demo", func(e outbox.Event) outbox.Event { e.Topic = ""; return e }},
		"no type":    {"demo", func(e outbox.Event) outbox.Event { e.Type = ""; return e }},
	} {
		if _, err := outbox.Write(ctx, nil, c.schema, c.ev(ok)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := outbox.New(outbox.Config{Schema: "demo", DSN: "postgres://h/db?sslmode=disable"}); err == nil {
		t.Error("New accepted a DSN without verify-full")
	}
	if _, err := outbox.New(outbox.Config{Schema: "demo", DSN: "postgres://h/db", AllowInsecureForTests: true, BatchSize: outbox.MaxBatchSize + 1}); err == nil {
		t.Error("New accepted an oversized batch")
	}
}
