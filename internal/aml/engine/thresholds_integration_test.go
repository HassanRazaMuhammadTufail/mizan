package engine_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/engine"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// TestChangedThresholds restarts the engine under other thresholds, as an
// operator who edits AML_RULES_FILE does, and pins what happens to alerts
// already raised (docs/design/aml.md, "Changing a threshold").
func TestChangedThresholds(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	analyst := db.Identity{Service: "aml", Actor: "user:analyst-1"}
	hour := 0 // stream time, shared by the cases: the engine's cursor only moves forward

	// in stores one inbound transfer of dirhams for cust, an hour after the last.
	in := func(t *testing.T, cust string, dirhams int64) {
		t.Helper()
		hour++
		id := fmt.Sprintf("p%03d", hour)
		m := store.Movement{ID: id + ":in", PaymentID: id, CustomerID: cust, AccountRef: "acct-" + cust, Direction: store.In,
			Channel: store.ChannelTransfer, AmountMinor: dirhams * 100, Currency: "AED",
			OccurredAt: start.Add(time.Duration(hour) * time.Hour), CounterpartyRef: "other-bank"}
		err := db.WithIdentity(ctx, d.App, db.Identity{Service: "aml", Actor: "system:aml-consumer"}, func(tx pgx.Tx) error {
			_, err := st.InsertMovements(ctx, tx, store.Source{Group: "aml.alerts", EventID: uuid.New(), Topic: "t"}, []store.Movement{m})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// startEngine is a restart: empty memory, the thresholds of file.
	startEngine := func(t *testing.T, file string) func() {
		t.Helper()
		cfg, err := rules.LoadConfig(strings.NewReader(file))
		if err != nil {
			t.Fatal(err)
		}
		e, err := engine.New(engine.Options{Store: st, Rules: cfg, Quiet: time.Millisecond,
			Identity: db.Identity{Service: "aml", Actor: "system:aml-engine"}})
		if err != nil {
			t.Fatal(err)
		}
		return func() {
			t.Helper()
			time.Sleep(10 * time.Millisecond) // past the quiet period
			for {
				n, err := e.Step(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					return
				}
			}
		}
	}
	alerts := func(t *testing.T, cust string, want int) []store.Alert {
		t.Helper()
		as, err := st.ListAlerts(ctx, analyst, store.Filter{CustomerID: cust}, store.PageKey{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(as) != want {
			t.Fatalf("%s: %d alerts, want %d: %+v", cust, len(as), want, as)
		}
		return as
	}

	// Stricter: the replay counts fewer hits than the stored alert has had,
	// so the engine's version of it is behind the stored one. New activity
	// must still reach the alert, keep its evidence and reopen it.
	t.Run("stricter extends the stored alert", func(t *testing.T) {
		drain := startEngine(t, `{}`)
		for range 7 {
			in(t, "c-strict", 9500)
		}
		drain()
		a := alerts(t, "c-strict", 1)[0]
		if a.Version != 3 || len(a.EvidenceIds) != 7 {
			t.Fatalf("before: %+v", a)
		}
		if _, err := st.CloseAlert(ctx, analyst, a.ID, "false_positive"); err != nil {
			t.Fatal(err)
		}
		drain = startEngine(t, `{"structuring": {"min_count": 7}}`)
		drain()
		if b := alerts(t, "c-strict", 1)[0]; b.Version != 3 || b.Status != store.StatusClosedNoAction {
			t.Fatalf("a restart alone changed the alert: %+v", b)
		}
		in(t, "c-strict", 9500)
		drain()
		b := alerts(t, "c-strict", 1)[0]
		if b.ID != a.ID || b.Version != 4 || len(b.EvidenceIds) != 8 || b.Status != store.StatusOpen {
			t.Fatalf("new activity did not reach the stored alert: %+v", b)
		}
	})

	// Looser: what the new thresholds would have caught earlier is not
	// raised at the restart, only when the pattern goes on; then with all
	// its evidence.
	t.Run("looser is not retroactive", func(t *testing.T) {
		drain := startEngine(t, `{}`)
		for range 4 {
			in(t, "c-loose", 9500)
		}
		drain()
		alerts(t, "c-loose", 0)
		drain = startEngine(t, `{"structuring": {"min_count": 3}}`)
		drain()
		alerts(t, "c-loose", 0)
		in(t, "c-loose", 9500)
		drain()
		if a := alerts(t, "c-loose", 1)[0]; len(a.EvidenceIds) != 5 {
			t.Fatalf("raised without the earlier evidence: %+v", a)
		}
	})

	// A known limit, pinned so a change to it is noticed: an alert's id
	// holds its first evidence event, so thresholds that let an earlier
	// event in give the continuing pattern a second alert.
	t.Run("an earlier first event raises a second alert", func(t *testing.T) {
		drain := startEngine(t, `{}`)
		in(t, "c-first", 7000)
		for range 5 {
			in(t, "c-first", 9500)
		}
		drain()
		alerts(t, "c-first", 1)
		drain = startEngine(t, `{"structuring": {"lower_percent": 60}}`)
		in(t, "c-first", 9500)
		drain()
		alerts(t, "c-first", 2)
	})
}
