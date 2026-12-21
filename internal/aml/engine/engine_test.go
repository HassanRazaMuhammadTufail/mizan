package engine

import (
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
)

func TestWatermark(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	ts := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	p := func(maxAt, updated time.Time) store.Progress {
		return store.Progress{MaxOccurredAt: maxAt, UpdatedAt: updated}
	}
	slack, quiet, stale := 5*time.Second, 2*time.Second, time.Minute

	if _, ok := Watermark(nil, 0, now, now, slack, quiet, stale); ok {
		t.Fatal("no partitions: nothing to evaluate")
	}
	// Two live partitions: the slower one bounds it, less the slack.
	wm, ok := Watermark([]store.Progress{p(ts(-10), now), p(ts(-30), now.Add(-time.Second))}, 0, now, now, slack, quiet, stale)
	if !ok || !wm.Equal(ts(-30).Add(-slack)) {
		t.Fatalf("live: %v %v", wm, ok)
	}
	// A partition idle for longer than stale does not hold it back.
	wm, _ = Watermark([]store.Progress{p(ts(-10), now), p(ts(-300), now.Add(-2*time.Minute))}, 0, now, now, slack, quiet, stale)
	if !wm.Equal(ts(-10).Add(-slack)) {
		t.Fatalf("stale partition held the watermark: %v", wm)
	}
	// Nothing new anywhere for quiet: evaluate everything.
	wm, _ = Watermark([]store.Progress{p(ts(-10), now.Add(-3*time.Second))}, 2, now, now, slack, quiet, stale)
	if !wm.Equal(farFuture) {
		t.Fatalf("quiet: %v", wm)
	}
	// A partition that has not reported holds everything back, until stale
	// has passed since the engine first saw progress.
	live := []store.Progress{p(ts(-10), now)}
	if _, ok := Watermark(live, 1, now, now.Add(-30*time.Second), slack, quiet, stale); ok {
		t.Fatal("ran ahead of a partition that has not reported")
	}
	if wm, ok := Watermark(live, 1, now, now.Add(-2*time.Minute), slack, quiet, stale); !ok || !wm.Equal(ts(-10).Add(-slack)) {
		t.Fatalf("a silent partition held the watermark past stale: %v %v", wm, ok)
	}
}

func TestMissing(t *testing.T) {
	prog := []store.Progress{{Topic: "a", Partition: 0}, {Topic: "a", Partition: 2}, {Topic: "b", Partition: 0}}
	if n := Missing(prog, map[string]int32{"a": 3, "c": 1}); n != 2 {
		t.Fatalf("missing %d, want 2 (a/1 and c/0)", n)
	}
	if Missing(prog, nil) != 0 {
		t.Fatal("no expectation, nothing missing")
	}
}

func TestEventMapping(t *testing.T) {
	m := store.Movement{ID: "p1:out", CustomerID: "c1", AccountRef: "a1", Direction: store.Out,
		Channel: store.ChannelPayroll, AmountMinor: 7, CounterpartyRef: "ext-1", PayeeID: "py"}
	ev := Event(m)
	if ev.Direction != rules.Out || ev.Channel != rules.ChannelPayroll || ev.AccountIBAN != "a1" ||
		ev.CounterpartyIBAN != "ext-1" || ev.ID != "p1:out" {
		t.Fatalf("%+v", ev)
	}
	if Event(store.Movement{Direction: store.In, Channel: store.ChannelCard}).Channel != rules.ChannelCard {
		t.Fatal("card")
	}
}

func TestNewChecksOptions(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("no store accepted")
	}
}
