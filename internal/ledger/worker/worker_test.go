package worker

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func date(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func TestDubaiHasNoDST(t *testing.T) {
	loc, err := Dubai()
	if err != nil {
		t.Fatal(err)
	}
	// Every day of a year, including both northern-hemisphere DST switch
	// dates, sits at UTC+4.
	for d := date(2026, 1, 1); d.Year() == 2026; d = d.AddDate(0, 0, 1) {
		_, off := time.Date(d.Year(), d.Month(), d.Day(), 12, 0, 0, 0, loc).Zone()
		if off != 4*3600 {
			t.Fatalf("%s: offset %ds, want +4h", d.Format(time.DateOnly), off)
		}
	}
}

func TestCutoff(t *testing.T) {
	loc, err := Dubai()
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseCutoff("18:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	d := date(2026, 3, 29) // Europe's DST switch day: irrelevant to Dubai
	if got, want := c.At(d), time.Date(2026, 3, 29, 14, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("cut-off at %s, want %s", got, want)
	}
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{time.Date(2026, 3, 29, 13, 59, 59, 0, time.UTC), false},
		{time.Date(2026, 3, 29, 14, 0, 0, 0, time.UTC), true}, // exactly 18:00 Dubai
		{time.Date(2026, 3, 30, 1, 0, 0, 0, time.UTC), true},  // overdue
		{time.Date(2026, 3, 28, 23, 0, 0, 0, time.UTC), false},
	} {
		if got := c.Due(d, time.Time{}, tc.now); got != tc.want {
			t.Errorf("Due(now=%s) = %v, want %v", tc.now, got, tc.want)
		}
	}
	// The business date's clock and zone are ignored: a date scanned from
	// Postgres arrives as UTC midnight.
	if !c.At(time.Date(2026, 3, 29, 23, 0, 0, 0, time.FixedZone("x", -10*3600))).Equal(c.At(d)) {
		t.Fatal("cut-off depends on the date's clock")
	}

	mid, err := ParseCutoff("24:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := mid.At(d), time.Date(2026, 3, 29, 20, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("24:00 cut-off at %s, want %s (midnight Dubai)", got, want)
	}
	// Same instant as a fixed +4 zone, all year.
	fixed := Cutoff{Hour: 24, Location: time.FixedZone("GST", 4*3600)}
	for d := date(2026, 1, 1); d.Year() == 2026; d = d.AddDate(0, 0, 7) {
		if !mid.At(d).Equal(fixed.At(d)) {
			t.Fatalf("%s: Asia/Dubai differs from UTC+4", d.Format(time.DateOnly))
		}
	}

	for _, bad := range []string{"", "18", "1800", "8:00", "18:0", "25:00", "24:01", "00:00", "18:60", "-1:00", "aa:bb"} {
		if _, err := ParseCutoff(bad, loc); err == nil {
			t.Errorf("ParseCutoff(%q) accepted", bad)
		}
	}
	if _, err := ParseCutoff("18:00", nil); err == nil {
		t.Error("nil location accepted")
	}
}

func TestEveryAndManual(t *testing.T) {
	opened := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	e := Every(time.Minute)
	if e.Due(time.Time{}, opened, opened.Add(59*time.Second)) || !e.Due(time.Time{}, opened, opened.Add(time.Minute)) {
		t.Fatal("Every is wrong")
	}
	if (Manual{}).Due(time.Time{}, opened, opened.Add(1000*time.Hour)) {
		t.Fatal("Manual closed by itself")
	}
}

func TestBackoff(t *testing.T) {
	for _, tc := range []struct {
		failures int
		want     time.Duration
	}{{0, time.Second}, {1, 2 * time.Second}, {3, 8 * time.Second}, {10, time.Minute}, {1000, time.Minute}} {
		if got := backoff(time.Second, tc.failures, time.Minute); got != tc.want {
			t.Errorf("backoff(%d) = %s, want %s", tc.failures, got, tc.want)
		}
	}
	// An interval above the cap is kept after a success.
	if got := backoff(10*time.Minute, 0, time.Minute); got != 10*time.Minute {
		t.Errorf("interval above cap: %s", got)
	}
}

// fakeJob counts ticks and fails or panics on request.
type fakeJob struct {
	name  string
	every time.Duration
	ticks atomic.Int64
	fail  atomic.Bool
	panik atomic.Bool
	block chan struct{} // if set, a tick waits on it or its ctx
}

func (f *fakeJob) Name() string            { return f.name }
func (f *fakeJob) Interval() time.Duration { return f.every }
func (f *fakeJob) Tick(ctx context.Context, _ Env) error {
	f.ticks.Add(1)
	if f.panik.Load() {
		panic("boom")
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.fail.Load() {
		return errors.New("fake failure")
	}
	return nil
}

func TestRunnerValidatesJobs(t *testing.T) {
	ok := &fakeJob{name: "ok", every: time.Second}
	for name, jobs := range map[string][]Job{
		"bad name":    {&fakeJob{name: "Bad Name", every: time.Second}},
		"duplicate":   {ok, &fakeJob{name: "ok", every: time.Second}},
		"no interval": {&fakeJob{name: "x"}},
		"nil job":     {nil},
	} {
		if _, err := newRunner(nil, Options{}, jobs...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewRunner(nil, Options{}, ok); err == nil {
		t.Error("nil pool accepted")
	}
}

func TestRunnerTicksBacksOffAndStops(t *testing.T) {
	fast := &fakeJob{name: "fast", every: 5 * time.Millisecond}
	failing := &fakeJob{name: "failing", every: 5 * time.Millisecond}
	failing.fail.Store(true)
	r, err := newRunner(nil, Options{MaxBackoff: time.Hour}, fast, failing)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- r.Run(ctx) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	// 5ms apart for ~300ms: dozens of ticks. Backing off 5,10,20,40,80,160ms:
	// at most ~7.
	if n := fast.ticks.Load(); n < 20 {
		t.Errorf("fast job ticked %d times", n)
	}
	if n := failing.ticks.Load(); n > 8 || n < 2 {
		t.Errorf("failing job ticked %d times; backoff not applied", n)
	}
	m := r.Metrics()
	if m.Get("failing", "errors") != failing.ticks.Load() || m.Get("failing", "last_success_unix") != 0 {
		t.Errorf("failing metrics: %v", m.Snapshot())
	}
	if m.Get("fast", "errors") != 0 || m.Get("fast", "runs") != fast.ticks.Load() || m.Get("fast", "last_success_unix") == 0 {
		t.Errorf("fast metrics: %v", m.Snapshot())
	}
}

func TestRunnerRecoversPanic(t *testing.T) {
	j := &fakeJob{name: "panicky", every: time.Hour}
	j.panik.Store(true)
	r, err := newRunner(nil, Options{}, j)
	if err != nil {
		t.Fatal(err)
	}
	err = r.RunOnce(context.Background(), j)
	if err == nil || !strings.Contains(err.Error(), "panicked: boom") {
		t.Fatalf("panic not reported: %v", err)
	}
	if r.Metrics().Get("panicky", "errors") != 1 {
		t.Fatal("panic not counted")
	}
}

func TestRunnerGrace(t *testing.T) {
	t.Run("in-flight tick may finish within grace", func(t *testing.T) {
		j := &fakeJob{name: "slow", every: time.Hour, block: make(chan struct{})}
		r, _ := newRunner(nil, Options{Grace: 5 * time.Second}, j)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error)
		go func() { done <- r.RunOnce(ctx, j) }()
		time.Sleep(20 * time.Millisecond)
		cancel()
		time.Sleep(20 * time.Millisecond)
		close(j.block) // the work finishes after the stop request
		if err := <-done; err != nil {
			t.Fatalf("tick within grace failed: %v", err)
		}
	})
	t.Run("in-flight tick is abandoned when grace runs out", func(t *testing.T) {
		j := &fakeJob{name: "stuck", every: time.Hour, block: make(chan struct{})}
		r, _ := newRunner(nil, Options{Grace: 50 * time.Millisecond}, j)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error)
		go func() { done <- r.RunOnce(ctx, j) }()
		time.Sleep(20 * time.Millisecond)
		start := time.Now()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if time.Since(start) < 40*time.Millisecond {
				t.Fatal("abandoned before the grace period")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("tick not abandoned")
		}
	})
}

func TestTriggerWakesDayClose(t *testing.T) {
	j, err := NewCloseBusinessDay(Manual{}, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	j.Trigger()
	j.Trigger() // coalesced
	if !j.forced.Load() {
		t.Fatal("trigger not recorded")
	}
	select {
	case <-j.wake():
	default:
		t.Fatal("trigger did not wake")
	}
	select {
	case <-j.wake():
		t.Fatal("second trigger not coalesced")
	default:
	}
	if _, err := NewCloseBusinessDay(nil, 0, nil); err == nil {
		t.Fatal("nil schedule accepted")
	}
}

func TestMetricsPublish(t *testing.T) {
	m := NewMetrics()
	m.add("j", "runs", 2)
	m.set("j", "g", 7)
	m.set("j", "g", 9)
	m.Publish("mizan_worker_test")
	m.Publish("mizan_worker_test") // second call is a no-op, not a panic
	if m.Get("j", "runs") != 2 || m.Get("j", "g") != 9 || len(m.Keys()) != 2 {
		t.Fatalf("metrics: %v", m.Snapshot())
	}
	if !strings.Contains(m.Var().String(), `"j.g": 9`) {
		t.Fatalf("expvar output: %s", m.Var().String())
	}
}
