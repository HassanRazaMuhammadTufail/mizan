package eod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func date(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := ParseDate(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// world is a fake bank: a ledger with an open day, a product engine whose
// postings are keyed like the real one's, a reconciler and a statements
// writer. Effects are counted where they land, calls where they are made.
type world struct {
	mu        sync.Mutex
	open      time.Time
	closed    map[string]time.Time
	sealed    map[string]bool
	closes    int // days the ledger closed
	expired   int // expired holds the hold-expiry worker has yet to void
	autoClose int // without a closer: close after this many DayStatus polls
	polls     int
	accounts  []string
	postings  map[string]int // idempotency key -> postings stored (must stay 1)
	files     map[string]int // statement file -> writes of distinct content (must stay 1)
	months    []string
	calls     map[string]int // step -> times its Run was called
}

func newWorld(open time.Time) *world {
	return &world{open: open, closed: map[string]time.Time{}, sealed: map[string]bool{},
		postings: map[string]int{}, files: map[string]int{}, calls: map[string]int{},
		accounts: []string{"a1", "a2", "a3"}}
}

func (w *world) OpenBusinessDate(context.Context) (time.Time, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.open, nil
}

func (w *world) DayStatus(_ context.Context, d time.Time) (DayStatus, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.polls++
	if w.autoClose > 0 && w.polls >= w.autoClose {
		w.closeLocked(d)
	}
	at, closed := w.closed[DateString(d)]
	return DayStatus{Exists: !d.After(w.open), Closed: closed, ClosedAt: at, Sealed: w.sealed[DateString(d)]}, nil
}

func (w *world) ExpiredHolds(context.Context, time.Time) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.expired
	if w.expired > 0 {
		w.expired-- // the worker voids one per poll
	}
	return n, nil
}

func (w *world) CustomerAccounts(context.Context, time.Time) ([]string, error) {
	return w.accounts, nil
}

// closeLocked closes d only if it is the open day, as DayCloser requires.
func (w *world) closeLocked(d time.Time) {
	if !w.open.Equal(d) {
		return
	}
	w.closed[DateString(d)] = time.Now()
	w.sealed[DateString(d)] = true
	w.open = d.AddDate(0, 0, 1)
	w.closes++
}

type closer struct{ w *world }

func (c closer) CloseDay(_ context.Context, d time.Time) error {
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	c.w.closeLocked(d)
	return nil
}

type product struct{ w *world }

func (p product) RunDay(_ context.Context, d time.Time) (string, error) {
	p.w.mu.Lock()
	defer p.w.mu.Unlock()
	for _, a := range p.w.accounts {
		k := "wakala:" + a + ":accrual:" + DateString(d)
		if p.w.postings[k] == 0 { // the ledger replays a known key
			p.w.postings[k]++
		}
	}
	return fmt.Sprintf("%d accruals", len(p.w.accounts)), nil
}

type writer struct{ w *world }

func (s writer) Month(_ context.Context, month string, accts []string) (string, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	s.w.months = append(s.w.months, month)
	for _, a := range accts {
		if s.w.files[month+"-"+a] == 0 { // an existing, verified file is kept
			s.w.files[month+"-"+a]++
		}
	}
	return fmt.Sprintf("%d statements", len(accts)), nil
}

// plan is the standard plan over the world, with every step's calls counted
// and an optional hook after each step's work.
func (w *world) plan(after func(ctx context.Context, step string) error) Planner {
	cfg := Config{Ledger: w, Closer: closer{w}, Product: product{w}, Statements: writer{w}}
	return func(d time.Time) []Step {
		steps := cfg.Plan(d)
		for i := range steps {
			s := steps[i]
			run := s.Run
			steps[i].Run = func(ctx context.Context, in Input) (string, error) {
				w.mu.Lock()
				w.calls[s.Name]++
				w.mu.Unlock()
				out, err := run(ctx, in)
				if err == nil && after != nil {
					if herr := after(ctx, s.Name); herr != nil {
						return "", herr
					}
				}
				return out, err
			}
		}
		return steps
	}
}

func noSleep(sleeps *[]time.Duration, mu *sync.Mutex) func(context.Context, time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		if mu != nil {
			mu.Lock()
			*sleeps = append(*sleeps, d)
			mu.Unlock()
		}
		return ctx.Err()
	}
}

func newOrch(t *testing.T, s Store, p Planner, owner string) *Orchestrator {
	t.Helper()
	o, err := New(s, p, Options{Owner: owner, sleep: noSleep(nil, nil)})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func states(t *testing.T, s Store, d time.Time) map[string]StepRecord {
	t.Helper()
	recs, err := s.Steps(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]StepRecord{}
	for _, r := range recs {
		m[r.Step] = r
	}
	return m
}

func TestValidate(t *testing.T) {
	run := func(context.Context, Input) (string, error) { return "", nil }
	for name, steps := range map[string][]Step{
		"cycle":    {{Name: "a", After: []string{"b"}, Run: run}, {Name: "b", After: []string{"a"}, Run: run}},
		"unknown":  {{Name: "a", After: []string{"zz"}, Run: run}},
		"dup":      {{Name: "a", Run: run}, {Name: "a", Run: run}},
		"bad name": {{Name: "A b", Run: run}},
		"no run":   {{Name: "a"}},
	} {
		if _, err := Validate(steps); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	order, err := Validate(Config{Ledger: newWorld(time.Time{})}.Plan(date(t, "2026-02-28")))
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	for i, n := range order {
		pos[n] = i
	}
	for _, s := range (Config{}).Plan(date(t, "2026-02-28")) {
		for _, d := range s.After {
			if pos[d] > pos[s.Name] {
				t.Errorf("%s ordered before its dependency %s", s.Name, d)
			}
		}
	}
}

func TestPlanAddsStatementsAtMonthEnd(t *testing.T) {
	names := func(d string) []string {
		var n []string
		for _, s := range (Config{}).Plan(date(t, d)) {
			n = append(n, s.Name)
		}
		return n
	}
	for d, want := range map[string]bool{"2026-02-27": false, "2026-02-28": true, "2028-02-28": false, "2028-02-29": true, "2026-12-31": true} {
		if got := slices.Contains(names(d), StepStatements); got != want {
			t.Errorf("%s: statements in plan = %v, want %v", d, got, want)
		}
	}
}

func TestFullRun(t *testing.T) {
	d := date(t, "2026-02-27")
	w := newWorld(d)
	w.expired = 2
	mem := NewMemStore()
	rep, err := newOrch(t, mem, w.plan(nil), "orch-a").Run(context.Background(), d)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !rep.Complete || len(rep.Blocked) != 0 || !mem.Completed(d) {
		t.Fatalf("report %+v", rep)
	}
	if !slices.Equal(rep.NotBuilt, []string{StepReconcile}) {
		t.Errorf("not built %v, want only reconcile", rep.NotBuilt)
	}
	if w.closes != 1 || !w.open.Equal(d.AddDate(0, 0, 1)) || len(w.postings) != 3 || len(w.months) != 0 {
		t.Errorf("world after run: closes %d open %s postings %d months %v", w.closes, DateString(w.open), len(w.postings), w.months)
	}
	recs := states(t, mem, d)
	if len(recs) != 7 {
		t.Errorf("%d steps logged, want 7 (no statements before month end)", len(recs))
	}
	var sum Summary
	if err := json.Unmarshal([]byte(recs[StepReport].Outcome), &sum); err != nil {
		t.Fatalf("report outcome: %v", err)
	}
	if sum.BusinessDate != "2026-02-27" || len(sum.Steps) != 6 || !slices.Equal(sum.NotBuilt, []string{StepReconcile}) {
		t.Errorf("summary %+v", sum)
	}
	// Running a finished date again does nothing.
	before := fmt.Sprint(w.calls)
	if _, err := newOrch(t, mem, w.plan(nil), "orch-b").Run(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(w.calls) != before || w.closes != 1 {
		t.Errorf("rerun of a finished date called steps: %v -> %v", before, w.calls)
	}
}

func TestMonthEndAddsStatements(t *testing.T) {
	d := date(t, "2026-02-28")
	w := newWorld(d)
	mem := NewMemStore()
	rep, err := newOrch(t, mem, w.plan(nil), "orch-a").Run(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.months, []string{"2026-02"}) || len(w.files) != 3 {
		t.Errorf("statements: months %v files %v", w.months, w.files)
	}
	if r := states(t, mem, d)[StepStatements]; r.State != Done || r.Outcome != "3 statements" {
		t.Errorf("statements step %+v", r)
	}
	if len(rep.Steps) != 8 {
		t.Errorf("%d steps", len(rep.Steps))
	}
}

// crashStore stops working (as a dead process would) once crash is called.
type crashStore struct {
	*MemStore
	crashed  bool
	mu       sync.Mutex
	finishAt string // crash right after this step's Finish is recorded
	crash    func()
}

var errCrashed = errors.New("process is dead")

func (c *crashStore) dead() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.crashed }

func (c *crashStore) Begin(ctx context.Context, d time.Time, o, s string) (int, error) {
	if c.dead() {
		return 0, errCrashed
	}
	return c.MemStore.Begin(ctx, d, o, s)
}

func (c *crashStore) Retrying(ctx context.Context, d time.Time, o, s, m string) error {
	if c.dead() {
		return errCrashed
	}
	return c.MemStore.Retrying(ctx, d, o, s, m)
}

func (c *crashStore) Fail(ctx context.Context, d time.Time, o, s, m string, p bool) error {
	if c.dead() {
		return errCrashed
	}
	return c.MemStore.Fail(ctx, d, o, s, m, p)
}

func (c *crashStore) Finish(ctx context.Context, d time.Time, o, s, out string) error {
	if c.dead() {
		return errCrashed
	}
	err := c.MemStore.Finish(ctx, d, o, s, out)
	if s == c.finishAt {
		c.crash()
	}
	return err
}

func (c *crashStore) Release(ctx context.Context, d time.Time, o string) error {
	if c.dead() {
		return errCrashed
	}
	return c.MemStore.Release(ctx, d, o)
}

func (c *crashStore) Acquire(ctx context.Context, d time.Time, o string, s []string, ttl time.Duration) (bool, error) {
	if c.dead() {
		return false, errCrashed
	}
	return c.MemStore.Acquire(ctx, d, o, s, ttl)
}

// TestCrashAfterEachStep kills the orchestrator after every step, both
// after the step's work and before the log records it, and right after the
// log records it. A second orchestrator then finishes the date. Every
// effect lands once, and every step the first one recorded done is not run
// again.
func TestCrashAfterEachStep(t *testing.T) {
	d := date(t, "2026-02-28")
	for _, step := range []string{StepOpenDay, StepProduct, StepHolds, StepClose, StepSeal, StepReconcile, StepStatements, StepReport} {
		for _, mode := range []string{"before-log", "after-log"} {
			t.Run(step+"/"+mode, func(t *testing.T) {
				w := newWorld(d)
				mem := NewMemStore()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cs := &crashStore{MemStore: mem}
				var doneAtCrash map[string]StepRecord
				cs.crash = func() {
					cs.mu.Lock()
					cs.crashed = true
					cs.mu.Unlock()
					doneAtCrash = states(t, mem, d)
					cancel()
				}
				var hook func(context.Context, string) error
				if mode == "before-log" {
					hook = func(ctx context.Context, s string) error {
						if s == step {
							cs.crash()
							return ctx.Err()
						}
						return nil
					}
				} else {
					cs.finishAt = step
				}
				_, err := newOrch(t, cs, w.plan(hook), "orch-a").Run(ctx, d)
				if err == nil {
					t.Fatal("the crashed run reported success")
				}

				// The dead process still holds the lease until it expires.
				b := newOrch(t, mem, w.plan(nil), "orch-b")
				if _, err := b.Run(context.Background(), d); !errors.Is(err, ErrLeaseHeld) {
					t.Fatalf("second orchestrator ran under a live lease: %v", err)
				}
				mem.Expire(d)
				rep, err := b.Run(context.Background(), d)
				if err != nil || !rep.Complete {
					t.Fatalf("rerun: %v %+v", err, rep)
				}

				if w.closes != 1 || !w.open.Equal(d.AddDate(0, 0, 1)) {
					t.Errorf("ledger closed %d days, open day %s", w.closes, DateString(w.open))
				}
				for k, n := range w.postings {
					if n != 1 {
						t.Errorf("posting %s stored %d times", k, n)
					}
				}
				if len(w.postings) != 3 || len(w.files) != 3 {
					t.Errorf("postings %d files %d, want 3 and 3", len(w.postings), len(w.files))
				}
				for _, f := range w.files {
					if f != 1 {
						t.Errorf("files %v", w.files)
					}
				}
				for s, n := range w.calls {
					if doneAtCrash[s].State == Done && n != 1 {
						t.Errorf("step %s was done before the crash but ran %d times", s, n)
					}
					if n > 2 {
						t.Errorf("step %s ran %d times", s, n)
					}
				}
				if w.calls[step] != map[string]int{"before-log": 2, "after-log": 1}[mode] {
					t.Errorf("crashed step %s ran %d times in mode %s", step, w.calls[step], mode)
				}
			})
		}
	}
}

func TestTwoOrchestratorsRace(t *testing.T) {
	d := date(t, "2026-02-27")
	w := newWorld(d)
	mem := NewMemStore()
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	hook := func(ctx context.Context, s string) error {
		if s == StepProduct {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return nil
	}
	type res struct {
		rep Report
		err error
	}
	out := make(chan res, 2)
	start := make(chan struct{})
	for _, owner := range []string{"orch-a", "orch-b"} {
		o := newOrch(t, mem, w.plan(hook), owner)
		go func() {
			<-start
			r, err := o.Run(context.Background(), d)
			out <- res{r, err}
		}()
	}
	close(start)
	first := <-out // the loser returns at once; the winner is held in product
	if !errors.Is(first.err, ErrLeaseHeld) {
		t.Fatalf("first result %v, want ErrLeaseHeld", first.err)
	}
	<-entered
	close(release)
	second := <-out
	if second.err != nil || !second.rep.Complete {
		t.Fatalf("winner: %v", second.err)
	}
	if w.calls[StepProduct] != 1 || w.closes != 1 {
		t.Errorf("product ran %d times, %d closes", w.calls[StepProduct], w.closes)
	}
}

// generic builds a plan of fake steps; fail decides each call's error.
func generic(calls map[string]int, mu *sync.Mutex, fail func(step string, call int) error, deps map[string][]string) Planner {
	return func(time.Time) []Step {
		var steps []Step
		for _, n := range []string{"a", "b", "c", "d"} {
			steps = append(steps, Step{Name: n, After: deps[n], Run: func(context.Context, Input) (string, error) {
				mu.Lock()
				calls[n]++
				c := calls[n]
				mu.Unlock()
				if err := fail(n, c); err != nil {
					return "", err
				}
				return n + " ok", nil
			}})
		}
		return steps
	}
}

// a -> b -> c, a -> d.
var chain = map[string][]string{"b": {"a"}, "c": {"b"}, "d": {"a"}}

func TestPermanentFailureBlocksDependentsOnly(t *testing.T) {
	d := date(t, "2026-03-02")
	mem := NewMemStore()
	calls := map[string]int{}
	var mu sync.Mutex
	broken := true
	plan := generic(calls, &mu, func(s string, _ int) error {
		if s == "b" && broken {
			return Permanent(errors.New("account mapping missing"))
		}
		return nil
	}, chain)
	rep, err := newOrch(t, mem, plan, "orch-a").Run(context.Background(), d)
	if !errors.Is(err, ErrIncomplete) {
		t.Fatalf("err %v", err)
	}
	st := states(t, mem, d)
	if st["a"].State != Done || st["d"].State != Done || st["b"].State != Failed || !st["b"].Permanent || st["c"].State != Pending {
		t.Fatalf("states %+v", st)
	}
	if !slices.Equal(rep.Blocked, []string{"c"}) || calls["c"] != 0 || calls["b"] != 1 {
		t.Errorf("blocked %v calls %v", rep.Blocked, calls)
	}
	if !strings.Contains(st["b"].Error, "account mapping missing") {
		t.Errorf("error not recorded: %q", st["b"].Error)
	}

	// A plain rerun does not retry a permanent failure, nor skip past it.
	broken = false
	if _, err := newOrch(t, mem, plan, "orch-a").Run(context.Background(), d); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("rerun: %v", err)
	}
	if calls["b"] != 1 || calls["c"] != 0 {
		t.Errorf("rerun ran a permanently failed step or its dependent: %v", calls)
	}

	// The operator reruns it; then the run completes.
	if err := mem.Rerun(context.Background(), d, "b", "user:ops-1", "mapping fixed in INC-42"); err != nil {
		t.Fatal(err)
	}
	if _, err := newOrch(t, mem, plan, "orch-a").Run(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if calls["a"] != 1 || calls["b"] != 2 || calls["c"] != 1 || calls["d"] != 1 {
		t.Errorf("calls %v", calls)
	}
	if a := mem.Audit(); len(a) != 1 || a[0].Action != ActionRerun || a[0].From != Failed || a[0].Actor != "user:ops-1" {
		t.Errorf("audit %+v", a)
	}
}

func TestTransientFailureRetriesWithBackoff(t *testing.T) {
	d := date(t, "2026-03-02")
	mem := NewMemStore()
	calls := map[string]int{}
	var mu sync.Mutex
	var sleeps []time.Duration
	var smu sync.Mutex
	failures := 2
	plan := generic(calls, &mu, func(s string, c int) error {
		if s == "b" && c <= failures {
			return errors.New("connection reset")
		}
		return nil
	}, chain)
	o, err := New(mem, plan, Options{Owner: "orch-a", MaxAttempts: 3, Backoff: time.Second, MaxBackoff: 3 * time.Second,
		sleep: noSleep(&sleeps, &smu)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Run(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if st := states(t, mem, d)["b"]; st.Attempts != 3 || st.State != Done {
		t.Errorf("b %+v", st)
	}
	if !slices.Equal(sleeps, []time.Duration{time.Second, 2 * time.Second}) {
		t.Errorf("backoff %v", sleeps)
	}

	// Out of attempts: failed, not permanent, and the next run tries again.
	d2 := d.AddDate(0, 0, 1)
	failures = 100
	calls["b"] = 0
	if _, err := o.Run(context.Background(), d2); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("err %v", err)
	}
	if st := states(t, mem, d2)["b"]; st.State != Failed || st.Permanent || st.Attempts != 3 {
		t.Errorf("b %+v", st)
	}
	failures = 0
	if _, err := o.Run(context.Background(), d2); err != nil {
		t.Fatal(err)
	}
	if st := states(t, mem, d2)["b"]; st.State != Done || st.Attempts != 4 {
		t.Errorf("b after rerun %+v", st)
	}
}

func TestMarkDoneIsAudited(t *testing.T) {
	d := date(t, "2026-03-02")
	mem := NewMemStore()
	calls := map[string]int{}
	var mu sync.Mutex
	plan := generic(calls, &mu, func(s string, _ int) error {
		if s == "b" {
			return Permanent(errors.New("rail statement never arrived"))
		}
		return nil
	}, chain)
	if _, err := newOrch(t, mem, plan, "orch-a").Run(context.Background(), d); !errors.Is(err, ErrIncomplete) {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, bad := range [][2]string{{"system:x", "a good reason"}, {"user:ops-1", ""}, {"ops", "a good reason"}} {
		if err := mem.MarkDone(ctx, d, "b", bad[0], bad[1]); !errors.Is(err, ErrBadRequest) {
			t.Errorf("mark done by %q reason %q: %v", bad[0], bad[1], err)
		}
	}
	if err := mem.MarkDone(ctx, d, "zz", "user:ops-1", "no such step"); !errors.Is(err, ErrUnknownStep) {
		t.Errorf("unknown step: %v", err)
	}
	// Not while a run holds the date.
	if ok, err := mem.Acquire(ctx, d, "orch-z", nil, time.Minute); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := mem.MarkDone(ctx, d, "b", "user:ops-1", "settled by phone"); !errors.Is(err, ErrRunInProgress) {
		t.Errorf("mark done under a live lease: %v", err)
	}
	if err := mem.Release(ctx, d, "orch-z"); err != nil {
		t.Fatal(err)
	}
	if len(mem.Audit()) != 0 {
		t.Fatalf("refused overrides were audited: %+v", mem.Audit())
	}
	if err := mem.MarkDone(ctx, d, "b", "user:ops-1", "reconciled by hand, INC-7"); err != nil {
		t.Fatal(err)
	}
	a := mem.Audit()
	if len(a) != 1 || a[0] != (AuditEntry{Action: ActionMarkDone, Subject: "2026-03-02/b", Actor: "user:ops-1", Reason: "reconciled by hand, INC-7", From: Failed}) {
		t.Errorf("audit %+v", a)
	}
	rep, err := newOrch(t, mem, plan, "orch-a").Run(ctx, d)
	if err != nil || !rep.Complete {
		t.Fatal(err)
	}
	st := states(t, mem, d)
	if !st["b"].Manual || !strings.Contains(st["b"].Outcome, "user:ops-1") || calls["b"] != 1 || calls["c"] != 1 {
		t.Errorf("b %+v calls %v", st["b"], calls)
	}
}

func TestWaitsForCutoffWithoutCloser(t *testing.T) {
	d := date(t, "2026-02-27")
	w := newWorld(d)
	w.autoClose = 4 // the ledger's own cut-off arrives on the fourth look
	var sleeps []time.Duration
	var smu sync.Mutex
	cfg := Config{Ledger: w, Product: product{w}, Poll: 7 * time.Second}
	o, err := New(NewMemStore(), cfg.Plan, Options{Owner: "orch-a", sleep: noSleep(&sleeps, &smu)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Run(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if w.closes != 1 || len(sleeps) == 0 || sleeps[0] != 7*time.Second {
		t.Errorf("closes %d sleeps %v", w.closes, sleeps)
	}

	// A wait that outlasts MaxWait fails the step, transiently.
	d2 := d.AddDate(0, 0, 1)
	w.autoClose = 0
	mem := NewMemStore()
	o, err = New(mem, cfg.Plan, Options{Owner: "orch-a", MaxWait: time.Nanosecond, sleep: noSleep(&sleeps, &smu)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Run(context.Background(), d2); !errors.Is(err, ErrIncomplete) {
		t.Fatal(err)
	}
	if st := states(t, mem, d2)[StepClose]; st.State != Failed || st.Permanent || !strings.Contains(st.Error, "waiting for the ledger") {
		t.Errorf("close %+v", st)
	}
}

func TestWrongBusinessDate(t *testing.T) {
	w := newWorld(date(t, "2026-02-27"))
	mem := NewMemStore()
	// A date the ledger has not reached: stopped before the product engine.
	d := date(t, "2026-03-01")
	if _, err := newOrch(t, mem, w.plan(nil), "orch-a").Run(context.Background(), d); !errors.Is(err, ErrIncomplete) {
		t.Fatal(err)
	}
	st := states(t, mem, d)
	if st[StepOpenDay].State != Failed || !st[StepOpenDay].Permanent || w.calls[StepProduct] != 0 || w.closes != 0 {
		t.Errorf("open-day %+v calls %v closes %d", st[StepOpenDay], w.calls, w.closes)
	}
	// A date closed before the product engine ran for it.
	w2 := newWorld(date(t, "2026-02-28"))
	d2 := date(t, "2026-02-27")
	w2.closed[DateString(d2)] = time.Now()
	if _, err := newOrch(t, mem, w2.plan(nil), "orch-a").Run(context.Background(), d2); !errors.Is(err, ErrIncomplete) {
		t.Fatal(err)
	}
	if st := states(t, mem, d2)[StepProduct]; st.State != Failed || !st.Permanent || len(w2.postings) != 0 {
		t.Errorf("product %+v", st)
	}
}

func TestLeaseLostStopsTheRun(t *testing.T) {
	d := date(t, "2026-02-27")
	w := newWorld(d)
	mem := NewMemStore()
	hook := func(ctx context.Context, s string) error {
		if s == StepProduct {
			// Another orchestrator takes over while this one is stalled.
			mem.Expire(d)
			if ok, err := mem.Acquire(ctx, d, "orch-b", nil, time.Hour); !ok || err != nil {
				return fmt.Errorf("takeover: %v: %w", ok, err)
			}
		}
		return nil
	}
	_, err := newOrch(t, mem, w.plan(hook), "orch-a").Run(context.Background(), d)
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("err %v", err)
	}
	if st := states(t, mem, d)[StepProduct]; st.State == Done {
		t.Errorf("a stale orchestrator recorded product done")
	}
	if w.calls[StepClose] != 0 {
		t.Errorf("a stale orchestrator went on to close the day")
	}
}

func TestPanicIsPermanent(t *testing.T) {
	d := date(t, "2026-03-02")
	mem := NewMemStore()
	plan := func(time.Time) []Step {
		return []Step{{Name: "a", Run: func(context.Context, Input) (string, error) { panic("boom") }}}
	}
	if _, err := newOrch(t, mem, plan, "orch-a").Run(context.Background(), d); !errors.Is(err, ErrIncomplete) {
		t.Fatal(err)
	}
	if st := states(t, mem, d)["a"]; st.State != Failed || !st.Permanent || !strings.Contains(st.Error, "boom") {
		t.Errorf("%+v", st)
	}
}

func TestBackoff(t *testing.T) {
	for f, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 10: 5 * time.Second} {
		if got := backoff(time.Second, f, 5*time.Second); got != want {
			t.Errorf("backoff(%d) = %s, want %s", f, got, want)
		}
	}
}

// inertProduct is a product runner that posts nothing, as cmd/eod's
// runner when products are not configured.
type inertProduct struct{ calls *int }

func (p inertProduct) RunDay(_ context.Context, d time.Time) (string, error) {
	*p.calls++
	return NotBuilt("products not configured for " + DateString(d)), nil
}

func (inertProduct) PostsNothing() {}

// A runner that posts nothing has no posting to date wrongly, so the product
// step runs it for a day the ledger has already closed (the compose stack:
// the ledger closes each day on its own cut-off, then eod runs for it).
func TestInertProductRunsForAClosedDay(t *testing.T) {
	w := newWorld(date(t, "2026-02-28"))
	d := date(t, "2026-02-27")
	w.closed[DateString(d)] = time.Now()
	var calls int
	step := Config{Ledger: w, Product: inertProduct{&calls}}
	out, err := step.product(context.Background(), Input{Date: d})
	if err != nil || !IsNotBuilt(out) || calls != 1 {
		t.Fatalf("out %q err %v calls %d", out, err, calls)
	}
	// A runner that posts keeps the refusal (TestWrongBusinessDate).
	if _, err := (Config{Ledger: w, Product: product{w}}).product(context.Background(), Input{Date: d}); err == nil || !IsPermanent(err) {
		t.Fatalf("posting runner on a closed day: %v", err)
	}
}
