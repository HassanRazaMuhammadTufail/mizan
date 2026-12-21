package engine_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/engine"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules/synthsrc"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// TestEngineMatchesDirectRun stores a synthetic population's movements
// (no Kafka, so the population can be larger than the end-to-end test's),
// evaluates them in batches with an engine replaced part-way, and checks
// the stored alerts against one direct run of the rules over the same
// events, and that each planted pattern raised exactly one alert.
func TestEngineMatchesDirectRun(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := synth.Generate(synth.Config{Seed: 5, Customers: 400, Days: 90})
	if err != nil {
		t.Fatal(err)
	}
	evs, err := synthsrc.Events(ds)
	if err != nil {
		t.Fatal(err)
	}
	ms := make([]store.Movement, len(evs))
	for i, ev := range evs {
		dir := store.In
		if ev.Direction == rules.Out {
			dir = store.Out
		}
		ch := store.ChannelTransfer
		switch ev.Channel {
		case rules.ChannelPayroll:
			ch = store.ChannelPayroll
		case rules.ChannelCard:
			ch = store.ChannelCard
		}
		ms[i] = store.Movement{ID: ev.ID + ":" + string(dir), PaymentID: ev.ID, CustomerID: ev.CustomerID,
			AccountRef: "ref-" + ev.AccountIBAN, Direction: dir, Channel: ch, AmountMinor: ev.AmountMinor,
			Currency: "AED", OccurredAt: ev.TS, PayeeID: ev.PayeeID, PayeeCreatedAt: ev.PayeeCreatedAt}
		if ev.CounterpartyIBAN != "" {
			ms[i].CounterpartyRef = "ref-" + ev.CounterpartyIBAN
		}
	}
	err = db.WithIdentity(ctx, d.App, db.Identity{Service: "aml", Actor: "system:aml-consumer"}, func(tx pgx.Tx) error {
		_, err := st.InsertMovements(ctx, tx, store.Source{Group: "aml.alerts", EventID: uuid.New(), Topic: "t", Partition: 0}, ms)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(ms, func(i, j int) bool {
		if !ms[i].OccurredAt.Equal(ms[j].OccurredAt) {
			return ms[i].OccurredAt.Before(ms[j].OccurredAt)
		}
		return ms[i].ID < ms[j].ID
	})
	direct := make([]rules.Event, len(ms))
	for i, m := range ms {
		direct[i] = engine.Event(m)
	}
	want, _, err := rules.Run(rules.DefaultConfig(), direct)
	if err != nil {
		t.Fatal(err)
	}

	newEngine := func() *engine.Engine {
		e, err := engine.New(engine.Options{Store: st, Rules: rules.DefaultConfig(), Batch: 2000,
			Identity: db.Identity{Service: "aml", Actor: "system:aml-engine"}, Quiet: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	time.Sleep(10 * time.Millisecond) // past the quiet period
	e := newEngine()
	total := 0
	for i := 0; ; i++ {
		if i == 3 {
			e = newEngine() // a successor with empty memory
		}
		n, err := e.Step(ctx)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if n == 0 {
			break
		}
		total += n
	}
	if total != len(ms) || e.Stats().Rebuilds != 1 || e.Stats().Late != 0 {
		t.Fatalf("evaluated %d of %d; stats %+v", total, len(ms), e.Stats())
	}
	got, err := st.ListAlerts(ctx, db.Identity{Service: "aml", Actor: "user:t"}, store.Filter{}, store.PageKey{}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]store.Alert{}
	for _, a := range got {
		byID[a.ID] = a
	}
	if len(byID) != len(want) || len(want) == 0 {
		t.Fatalf("stored %d alerts, direct run %d", len(byID), len(want))
	}
	for _, w := range want {
		if g, ok := byID[w.ID]; !ok || int(g.Version) != w.Version || len(g.EvidenceIds) != len(w.EventIDs) {
			t.Fatalf("alert %s: got %+v, want %+v", w.ID, g, w)
		}
	}
	checkInstances(t, ds, want)
}

// checkInstances: every planted suspicious instance is found by exactly one
// alert of its rule (customer and window overlap, as cmd/amleval matches).
func checkInstances(t *testing.T, ds *synth.Dataset, alerts []rules.Alert) {
	t.Helper()
	typRule := map[string]string{synth.Structuring: rules.RuleStructuring, synth.Funnel: rules.RuleRapidInOut,
		synth.Velocity: rules.RuleVelocity, synth.Ring: rules.RuleRing, synth.Dormant: rules.RuleDormant}
	type inst struct {
		typ        string
		custs      map[string]bool
		start, end time.Time
	}
	byID := map[string]*inst{}
	for _, l := range ds.Labels {
		if !l.Suspicious {
			continue
		}
		in := byID[l.InstanceID]
		if in == nil {
			s, _ := time.Parse(time.RFC3339, l.WindowStart)
			e, _ := time.Parse(time.RFC3339, l.WindowEnd)
			in = &inst{typ: l.Typology, custs: map[string]bool{}, start: s, end: e}
			byID[l.InstanceID] = in
		}
		in.custs[l.CustomerID] = true
	}
	if len(byID) == 0 {
		t.Fatal("no planted instances")
	}
	perRule := map[string]int{}
	for id, in := range byID {
		n := 0
		for _, a := range alerts {
			if a.Rule != typRule[in.typ] || a.End.Before(in.start) || in.end.Before(a.Start) {
				continue
			}
			for _, c := range a.Customers {
				if in.custs[c] {
					n++
					break
				}
			}
		}
		if n != 1 {
			t.Errorf("instance %s (%s): %d alerts, want exactly 1", id, in.typ, n)
		}
		perRule[in.typ]++
	}
	t.Logf("planted instances checked: %v", perRule)
}
