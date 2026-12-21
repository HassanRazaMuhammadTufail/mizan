package rules

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

var t0 = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

func ev(id, cust string, at time.Duration, dir Direction, amt int64) Event {
	return Event{ID: id, CustomerID: cust, AccountIBAN: "AE-" + cust, TS: t0.Add(at), Direction: dir, AmountMinor: amt * aed, Channel: ChannelTransfer}
}

func run(t *testing.T, cfg Config, evs []Event) []Alert {
	t.Helper()
	a, _, err := Run(cfg, evs)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func structuringStream(n int, step time.Duration) []Event {
	var evs []Event
	for i := 0; i < n; i++ {
		e := ev(fmt.Sprintf("s%02d", i), "c1", time.Duration(i)*step, In, 9500)
		e.CounterpartyIBAN = "X"
		evs = append(evs, e)
	}
	return evs
}

func TestStructuringOneAlertExtended(t *testing.T) {
	a := run(t, DefaultConfig(), structuringStream(20, 3*time.Hour))
	if len(a) != 1 {
		t.Fatalf("want 1 alert for a continuing pattern, got %d", len(a))
	}
	if a[0].Rule != RuleStructuring || a[0].CustomerID != "c1" || a[0].Version != 16 {
		t.Fatalf("unexpected alert %+v", a[0])
	}
	if a[0].EventIDs[0] != "s00" || !a[0].End.Equal(t0.Add(57*time.Hour)) || !a[0].Start.Equal(t0) {
		t.Fatalf("window or evidence wrong: %+v", a[0])
	}
}

func TestStructuringBoundaries(t *testing.T) {
	cfg := DefaultConfig()
	for name, amt := range map[string]int64{"at threshold": 10000, "below lower": 7999} {
		var evs []Event
		for i := 0; i < 10; i++ {
			evs = append(evs, ev(fmt.Sprintf("e%d", i), "c1", time.Duration(i)*time.Hour, In, amt))
		}
		if a := run(t, cfg, evs); len(a) != 0 {
			t.Errorf("%s: want no alert, got %d", name, len(a))
		}
	}
	// 4 is below MinCount; 5 raises.
	if a := run(t, cfg, structuringStream(4, time.Hour)); len(a) != 0 {
		t.Errorf("4 transfers should not alert")
	}
	if a := run(t, cfg, structuringStream(5, time.Hour)); len(a) != 1 {
		t.Errorf("5 transfers should alert once")
	}
	// Spread wider than the window: never 5 inside 7 days.
	if a := run(t, cfg, structuringStream(10, 2*day)); len(a) != 0 {
		t.Errorf("transfers 2 days apart: want none, got %d", len(a))
	}
}

func TestPatternInstanceSplitsAfterSilence(t *testing.T) {
	first := structuringStream(6, time.Hour)
	var second []Event
	for i, e := range structuringStream(6, time.Hour) {
		e.ID = fmt.Sprintf("later%d", i)
		e.TS = e.TS.Add(30 * day)
		second = append(second, e)
	}
	a := run(t, DefaultConfig(), append(first, second...))
	if len(a) != 2 {
		t.Fatalf("a pattern 30 days later is a new instance: want 2 alerts, got %d", len(a))
	}
	// Within the merge gap it is the same instance.
	var near []Event
	for i, e := range structuringStream(6, time.Hour) {
		e.ID = fmt.Sprintf("near%d", i)
		e.TS = e.TS.Add(3 * day)
		near = append(near, e)
	}
	if a := run(t, DefaultConfig(), append(structuringStream(6, time.Hour), near...)); len(a) != 1 {
		t.Fatalf("overlapping windows are one instance: got %d alerts", len(a))
	}
}

func TestReplayIsIdempotent(t *testing.T) {
	evs := structuringStream(12, time.Hour)
	eng, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	var b Book
	for pass := 0; pass < 2; pass++ {
		for _, e := range evs {
			us, err := eng.Process(e)
			if err != nil {
				t.Fatal(err)
			}
			if pass == 1 && len(us) != 0 {
				t.Fatalf("replay produced updates: %+v", us)
			}
			b.Apply(us)
		}
	}
	once := run(t, DefaultConfig(), evs)
	if !reflect.DeepEqual(once, b.Alerts()) {
		t.Fatalf("replayed stream differs:\n%+v\n%+v", once, b.Alerts())
	}
	if eng.Stats().Duplicates != len(evs) {
		t.Fatalf("want %d duplicates, got %d", len(evs), eng.Stats().Duplicates)
	}
	// Two fresh engines give identical alerts and ids.
	if !reflect.DeepEqual(once, run(t, DefaultConfig(), evs)) {
		t.Fatal("not deterministic")
	}
}

func TestSameInstantDistinctEventsBothCount(t *testing.T) {
	cfg := DefaultConfig()
	var evs []Event
	for i := 0; i < 5; i++ {
		evs = append(evs, ev(fmt.Sprintf("same%d", i), "c1", 0, In, 9000))
	}
	if a := run(t, cfg, evs); len(a) != 1 {
		t.Fatalf("five events at one instant: want 1 alert, got %d", len(a))
	}
}

func funnel(inChan string, outPct int64, payeeAge time.Duration) []Event {
	in := ev("in1", "c1", 0, In, 40000)
	in.Channel = inChan
	out := ev("out1", "c1", 90*time.Minute, Out, 40000*outPct/100)
	out.PayeeID, out.PayeeCreatedAt = "p1", out.TS.Add(-payeeAge)
	return []Event{in, out}
}

func TestRapidInOut(t *testing.T) {
	cfg := DefaultConfig()
	if a := run(t, cfg, funnel(ChannelTransfer, 95, time.Hour)); len(a) != 1 || a[0].Rule != RuleRapidInOut {
		t.Fatalf("want one rapid_in_out alert, got %+v", a)
	}
	if a := run(t, cfg, funnel(ChannelPayroll, 95, time.Hour)); len(a) != 0 {
		t.Errorf("payroll inflow must not raise (salary then new landlord)")
	}
	cfg.RapidInOut.IncludePayroll = true
	if a := run(t, cfg, funnel(ChannelPayroll, 95, time.Hour)); len(a) != 1 {
		t.Errorf("IncludePayroll should raise")
	}
	cfg = DefaultConfig()
	if a := run(t, cfg, funnel(ChannelTransfer, 80, time.Hour)); len(a) != 0 {
		t.Errorf("80%% out is below the 88%% threshold")
	}
	if a := run(t, cfg, funnel(ChannelTransfer, 95, 5*day)); len(a) != 0 {
		t.Errorf("an old payee is not new")
	}
	evs := funnel(ChannelTransfer, 95, time.Hour)
	evs[1].TS = evs[1].TS.Add(5 * hour)
	evs[1].PayeeCreatedAt = evs[1].TS.Add(-time.Hour)
	if a := run(t, cfg, evs); len(a) != 0 {
		t.Errorf("outflow 6.5h later is outside the 4h window")
	}
}

func TestRapidInOutRoundsAreOneAlert(t *testing.T) {
	var evs []Event
	for r := 0; r < 4; r++ {
		base := time.Duration(r) * 10 * time.Hour
		in := ev(fmt.Sprintf("in%d", r), "c1", base, In, 50000)
		out := ev(fmt.Sprintf("out%d", r), "c1", base+time.Hour, Out, 47000)
		out.PayeeID, out.PayeeCreatedAt = "p1", t0.Add(-time.Minute)
		evs = append(evs, in, out)
	}
	a := run(t, DefaultConfig(), evs)
	if len(a) != 1 || a[0].Version != 4 {
		t.Fatalf("want one alert extended 4 times, got %+v", a)
	}
}

func TestVelocity(t *testing.T) {
	cfg := DefaultConfig()
	var evs []Event
	// A quiet history of 1 event a day for 10 days, then 40 in an hour.
	for d := 0; d < 10; d++ {
		evs = append(evs, ev(fmt.Sprintf("h%d", d), "c1", time.Duration(d)*day, Out, 20))
	}
	for i := 0; i < 40; i++ {
		evs = append(evs, ev(fmt.Sprintf("b%02d", i), "c1", 10*day+time.Duration(i)*time.Minute, Out, 20))
	}
	a := run(t, cfg, evs)
	if len(a) != 1 || a[0].Rule != RuleVelocity {
		t.Fatalf("want one velocity alert, got %+v", a)
	}
	// Below the floor: 29 events never alert, whatever the baseline.
	if a := run(t, cfg, evs[:10+29]); len(a) != 0 {
		t.Errorf("29 events are below the floor")
	}
	// A busy customer: 12 a day normally, 40 in a day is under 5x.
	var busy []Event
	for d := 0; d < 12; d++ {
		for i := 0; i < 12; i++ {
			busy = append(busy, ev(fmt.Sprintf("n%d-%d", d, i), "c2", time.Duration(d)*day+time.Duration(i)*time.Hour/2, In, 30))
		}
	}
	for i := 0; i < 40; i++ {
		busy = append(busy, ev(fmt.Sprintf("m%d", i), "c2", 12*day+time.Duration(i)*time.Minute, In, 30))
	}
	if a := run(t, cfg, busy); len(a) != 0 {
		t.Errorf("a naturally busy customer must not alert at 40 vs baseline 12: %+v", a)
	}
}

func TestRing(t *testing.T) {
	cfg := DefaultConfig()
	custs := []string{"a", "b", "c", "d"}
	var evs []Event
	at := time.Duration(0)
	for h := 0; h < 12; h++ {
		from, to := custs[h%4], custs[(h+1)%4]
		e := ev(fmt.Sprintf("hop%02d", h), to, at, In, 20000)
		e.AccountIBAN, e.CounterpartyIBAN = "AE-"+to, "AE-"+from
		evs = append(evs, e)
		at += 2 * time.Hour
	}
	a := run(t, cfg, evs)
	if len(a) != 1 || a[0].Rule != RuleRing {
		t.Fatalf("want one ring alert for 3 laps, got %+v", a)
	}
	if !reflect.DeepEqual(a[0].Customers, custs) || a[0].CustomerID != "a" {
		t.Fatalf("members %v lead %s", a[0].Customers, a[0].CustomerID)
	}
	// Non-round amount: no ring.
	for i := range evs {
		evs[i].AmountMinor = 1234567
	}
	if a := run(t, cfg, evs); len(a) != 0 {
		t.Errorf("non-round amounts must not form a ring")
	}
	// A chain that never returns is not a ring.
	var chain []Event
	for h := 0; h < 6; h++ {
		e := ev(fmt.Sprintf("ch%d", h), fmt.Sprintf("x%d", h+1), time.Duration(h)*time.Hour, In, 20000)
		e.AccountIBAN, e.CounterpartyIBAN = fmt.Sprintf("AE-x%d", h+1), fmt.Sprintf("AE-x%d", h)
		chain = append(chain, e)
	}
	if a := run(t, cfg, chain); len(a) != 0 {
		t.Errorf("a chain is not a cycle")
	}
}

func TestDormant(t *testing.T) {
	cfg := DefaultConfig()
	mk := func(quiet time.Duration, outPct int64) []Event {
		evs := []Event{ev("old", "c1", 0, Out, 50)}
		in := ev("in", "c1", quiet, In, 30000)
		out := ev("out", "c1", quiet+time.Hour, Out, 30000*outPct/100)
		out.PayeeID, out.PayeeCreatedAt = "p9", out.TS.Add(-10*day) // not new: only dormant should fire
		return append(evs, in, out)
	}
	if a := run(t, cfg, mk(60*day, 90)); len(a) != 1 || a[0].Rule != RuleDormant {
		t.Fatalf("want one dormant alert, got %+v", a)
	}
	if a := run(t, cfg, mk(20*day, 90)); len(a) != 0 {
		t.Errorf("only 20 quiet days must not alert")
	}
	if a := run(t, cfg, mk(60*day, 30)); len(a) != 0 {
		t.Errorf("30%% out is not in-and-out")
	}
	// Quiet is measured across eviction of window state.
	evs := mk(60*day, 90)
	eng, _ := New(cfg)
	var b Book
	for _, e := range evs {
		us, _ := eng.Process(e)
		b.Apply(us)
	}
	if len(b.Alerts()) != 1 || eng.Stats().Customers != 1 {
		t.Fatalf("want one dormant alert after 60 quiet days (state was evicted in between): %+v", eng.Stats())
	}
}

func TestEvictionBoundsState(t *testing.T) {
	cfg := DefaultConfig()
	eng, _ := New(cfg)
	for i := 0; i < 3000; i++ {
		e := ev(fmt.Sprintf("e%d", i), fmt.Sprintf("c%d", i), time.Duration(i)*time.Hour, Out, 20)
		if _, err := eng.Process(e); err != nil {
			t.Fatal(err)
		}
	}
	s := eng.Stats()
	if s.Customers > 30*24+2 || s.Quiet+s.Customers != 3000 {
		t.Fatalf("idle customers must be evicted to the quiet map: %+v", s)
	}
	// One customer, endless activity: window state stays capped.
	eng, _ = New(cfg)
	for i := 0; i < 20000; i++ {
		e := ev(fmt.Sprintf("v%d", i), "busy", time.Duration(i)*time.Second, Out, 20)
		if _, err := eng.Process(e); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(eng.custs["busy"].recent); n > cfg.MaxWindowEvents {
		t.Fatalf("recent window grew to %d", n)
	}
}

func TestInvalidEvents(t *testing.T) {
	eng, _ := New(DefaultConfig())
	for _, e := range []Event{{}, {ID: "x", CustomerID: "c", TS: t0, Direction: In}, {ID: "x", CustomerID: "c", TS: t0, AmountMinor: 5}} {
		if _, err := eng.Process(e); err == nil {
			t.Errorf("want error for %+v", e)
		}
	}
	if eng.Stats().Invalid != 3 {
		t.Fatal("invalid not counted")
	}
}

func TestConfigValidate(t *testing.T) {
	c := DefaultConfig()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Structuring.LowerPercent = 100
	c.Velocity.Floor = 1
	if err := c.Validate(); err == nil {
		t.Fatal("want error")
	}
}

func TestAlertsHaveNoNames(t *testing.T) {
	a := run(t, DefaultConfig(), structuringStream(6, time.Hour))
	for _, al := range a {
		if al.Reason == "" || al.ID == "" || len(al.EventIDs) == 0 {
			t.Fatalf("incomplete alert %+v", al)
		}
	}
}
