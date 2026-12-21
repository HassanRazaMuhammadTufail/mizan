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
	p := func(part int32, maxAt, updated time.Time) store.Progress {
		return store.Progress{Topic: "t", Partition: part, MaxOccurredAt: maxAt, UpdatedAt: updated}
	}
	k := func(part int32) Partition { return Partition{"t", part} }
	slack, quiet := 5*time.Second, 2*time.Second
	wantWM := func(name string, got time.Time, ok bool, want time.Time) {
		t.Helper()
		if !ok || !got.Equal(want) {
			t.Fatalf("%s: got %v %v, want %v", name, got, ok, want)
		}
	}

	if _, ok := Watermark(nil, nil, true, now, slack, quiet); ok {
		t.Fatal("no partitions: nothing to evaluate")
	}
	// Two live partitions: the slower one bounds it, less the slack.
	two := []store.Progress{p(0, ts(-10), now), p(1, ts(-30), now.Add(-time.Second))}
	wm, ok := Watermark(two, map[Partition]int64{k(0): 3, k(1): 0}, false, now, slack, quiet)
	wantWM("live", wm, ok, ts(-30).Add(-slack))

	// A partition that is behind holds the watermark however long it has
	// been silent: the consumer is slow, not the partition idle (#144).
	slow := []store.Progress{p(0, ts(-10), now), p(1, ts(-300), now.Add(-time.Hour))}
	wm, ok = Watermark(slow, map[Partition]int64{k(0): 0, k(1): 4000}, false, now, slack, quiet)
	wantWM("slow partition", wm, ok, ts(-300).Add(-slack))
	// Caught up and silent for quiet, it is idle and holds nothing.
	wm, ok = Watermark(slow, map[Partition]int64{k(0): 0, k(1): 0}, false, now, slack, quiet)
	wantWM("idle partition", wm, ok, ts(-10).Add(-slack))
	// A partition the lag report leaves out counts as behind.
	wm, ok = Watermark(slow, map[Partition]int64{k(0): 0}, false, now, slack, quiet)
	wantWM("unknown lag", wm, ok, ts(-300).Add(-slack))

	// Behind and nothing stored yet: hold everything back, for as long
	// as it takes.
	live := []store.Progress{p(0, ts(-10), now.Add(-time.Hour))}
	if _, ok := Watermark(live, map[Partition]int64{k(0): 0, k(1): 1, k(2): 0}, false, now, slack, quiet); ok {
		t.Fatal("ran ahead of a partition the consumer has not reached")
	}
	// A partition with nothing in it (or nothing AML stores) does not.
	wm, ok = Watermark(live, map[Partition]int64{k(0): 0, k(1): 0, k(2): 0}, false, now, slack, quiet)
	wantWM("all caught up and quiet", wm, ok, farFuture)

	// Caught up but stored something within quiet: still holds.
	recent := []store.Progress{p(0, ts(-10), now.Add(-time.Second)), p(1, ts(-20), now.Add(-3*time.Second))}
	wm, ok = Watermark(recent, map[Partition]int64{k(0): 0, k(1): 0}, false, now, slack, quiet)
	wantWM("recent", wm, ok, ts(-10).Add(-slack))

	// Without a lag source every partition counts as caught up.
	wm, ok = Watermark(recent, nil, true, now, slack, quiet)
	wantWM("no lag source", wm, ok, ts(-10).Add(-slack))
	wm, ok = Watermark(recent, nil, true, now.Add(time.Minute), slack, quiet)
	wantWM("no lag source, quiet", wm, ok, farFuture)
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
