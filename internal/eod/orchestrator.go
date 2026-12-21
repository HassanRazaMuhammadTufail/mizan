// Package eod runs the bank's end of day for one business date as a DAG of
// steps: the product engine's daily run, the ledger's hold expiry and day
// close, the signed seal, reconciliation, month-end statements and a report.
// See docs/design/end-of-day.md.
//
// Every step is idempotent where its effect lives (ledger idempotency keys,
// deterministic statement files), so running a step twice is safe. The run
// log (Store) says which steps are known to be done, so a rerun after a
// crash skips them and resumes the rest. A lease on the business date lets
// one orchestrator at a time run it.
package eod

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ParseDate parses a business date, YYYY-MM-DD.
func ParseDate(s string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: business date %q, want YYYY-MM-DD", ErrBadRequest, s)
	}
	return t, nil
}

// DateString formats a business date as YYYY-MM-DD.
func DateString(d time.Time) string { return d.Format(time.DateOnly) }

// civil drops clock and zone from a date, so dates compare with Equal.
func civil(d time.Time) time.Time {
	y, m, day := d.Date()
	return time.Date(y, m, day, 0, 0, 0, 0, time.UTC)
}

// Input is what a step gets.
type Input struct {
	Date time.Time
	// Results are the outcomes of the steps already done, by name; every
	// dependency is among them.
	Results map[string]string
	// Attempt counts from 1 across restarts.
	Attempt int
}

// Step is one node of the DAG.
type Step struct {
	// Name: lower case, digits and '-', at most 32 characters.
	Name string
	// After names the steps that must be done before this one starts.
	After []string
	// Run does the work and returns a short outcome for the report. It must
	// be idempotent: it may run again after a crash at any point, including
	// after its effect and before the log recorded it. Wrap an error with
	// Permanent if retrying cannot help, or return NotYet to wait.
	Run func(ctx context.Context, in Input) (string, error)
}

var stepNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Validate checks names, dependencies and that the steps form a DAG. It
// returns the names in a topological order.
func Validate(steps []Step) ([]string, error) {
	byName := map[string]Step{}
	for _, s := range steps {
		if !stepNameRE.MatchString(s.Name) {
			return nil, fmt.Errorf("eod: invalid step name %q", s.Name)
		}
		if _, dup := byName[s.Name]; dup {
			return nil, fmt.Errorf("eod: duplicate step %q", s.Name)
		}
		if s.Run == nil {
			return nil, fmt.Errorf("eod: step %q has no Run", s.Name)
		}
		byName[s.Name] = s
	}
	const (
		unseen = iota
		visiting
		visited
	)
	mark := map[string]int{}
	var order []string
	var visit func(n string, path []string) error
	visit = func(n string, path []string) error {
		switch mark[n] {
		case visiting:
			return fmt.Errorf("eod: dependency cycle %s", strings.Join(append(path, n), " -> "))
		case visited:
			return nil
		}
		mark[n] = visiting
		deps := append([]string(nil), byName[n].After...)
		sort.Strings(deps)
		for _, d := range deps {
			if _, ok := byName[d]; !ok {
				return fmt.Errorf("eod: step %q depends on unknown step %q", n, d)
			}
			if err := visit(d, append(path, n)); err != nil {
				return err
			}
		}
		mark[n] = visited
		order = append(order, n)
		return nil
	}
	names := make([]string, 0, len(steps))
	for _, s := range steps {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := visit(n, nil); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// Options tune an Orchestrator. Zero values take the defaults.
type Options struct {
	// Owner names this orchestrator in the lease. Default host:pid.
	Owner string
	// LeaseTTL is how long the lease lasts without renewal. Default 60s.
	LeaseTTL time.Duration
	// RenewEvery is how often the lease is renewed. Default LeaseTTL/3.
	RenewEvery time.Duration
	// MaxAttempts bounds the attempts of a step that fails transiently,
	// per run. Default 5.
	MaxAttempts int
	// Backoff is the wait after the first transient failure, doubling up
	// to MaxBackoff. Defaults 2s and 2m.
	Backoff, MaxBackoff time.Duration
	// MaxWait bounds how long one run lets a step wait (NotYet) before it
	// records the step failed (transient, so the next run tries again).
	// Default 12h.
	MaxWait time.Duration
	// AttemptTimeout bounds one attempt of a step. Default none.
	AttemptTimeout time.Duration
	// Logger, default discard.
	Logger *slog.Logger

	// sleep waits for d or until ctx ends; tests replace it.
	sleep func(ctx context.Context, d time.Duration) error
}

func (o *Options) defaults() {
	if o.Owner == "" {
		h, _ := os.Hostname()
		if h == "" {
			h = "eod"
		}
		o.Owner = h + ":" + strconv.Itoa(os.Getpid())
	}
	if o.LeaseTTL <= 0 {
		o.LeaseTTL = time.Minute
	}
	if o.RenewEvery <= 0 {
		o.RenewEvery = o.LeaseTTL / 3
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 5
	}
	if o.Backoff <= 0 {
		o.Backoff = 2 * time.Second
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 2 * time.Minute
	}
	if o.MaxWait <= 0 {
		o.MaxWait = 12 * time.Hour
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.sleep == nil {
		o.sleep = sleepCtx
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Planner returns the DAG for a business date. It must return the same
// steps for the same date every time.
type Planner func(date time.Time) []Step

// Orchestrator runs the DAG for a business date against a run log.
type Orchestrator struct {
	store Store
	plan  Planner
	opts  Options
}

// New returns an Orchestrator.
func New(store Store, plan Planner, o Options) (*Orchestrator, error) {
	if store == nil || plan == nil {
		return nil, errors.New("eod: New needs a store and a planner")
	}
	o.defaults()
	if !ownerRE.MatchString(o.Owner) {
		return nil, fmt.Errorf("eod: invalid owner %q", o.Owner)
	}
	return &Orchestrator{store: store, plan: plan, opts: o}, nil
}

// Report is the state of a business date's run when Run returned.
type Report struct {
	Date     time.Time
	Steps    []StepRecord // sorted by name
	Complete bool         // every step done
	Blocked  []string     // not run because a dependency is not done
	NotBuilt []string     // done, but placeholders for work that does not exist
}

// outcome is how a step ended in this run.
type outcome int

const (
	outDone    outcome = iota // done (now or before)
	outFailed                 // recorded failed
	outBlocked                // a dependency is not done
	outAborted                // the run stopped (context, lease) mid-step
)

// Run runs the DAG for date until every step is done or cannot progress. It
// returns ErrLeaseHeld if another orchestrator holds the date, ErrLeaseLost
// if this one lost it, ErrIncomplete if some step is not done, and the
// context's error if ctx ended. The report is filled in every case but the
// first.
func (o *Orchestrator) Run(ctx context.Context, date time.Time) (Report, error) {
	date = civil(date)
	steps := o.plan(date)
	order, err := Validate(steps)
	if err != nil {
		return Report{}, err
	}
	log := o.opts.Logger.With(slog.String("business_date", DateString(date)), slog.String("owner", o.opts.Owner))

	ok, err := o.store.Acquire(ctx, date, o.opts.Owner, order, o.opts.LeaseTTL)
	if err != nil {
		return Report{}, fmt.Errorf("eod: acquire lease: %w", err)
	}
	if !ok {
		return Report{}, ErrLeaseHeld
	}
	log.InfoContext(ctx, "end of day started", slog.Int("steps", len(steps)))

	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		o.renew(runCtx, cancel, date, order)
	}()

	recs, err := o.store.Steps(runCtx, date)
	if err != nil {
		cancel(nil)
		<-renewDone
		return Report{}, fmt.Errorf("eod: read run log: %w", err)
	}
	r := &dagRun{o: o, date: date, log: log, cancel: cancel, results: map[string]string{},
		recs: map[string]StepRecord{}, outcomes: map[string]outcome{}, done: map[string]chan struct{}{}}
	for _, rec := range recs {
		r.recs[rec.Step] = rec
		if rec.State == Done {
			r.results[rec.Step] = rec.Outcome
		}
	}
	for _, s := range steps {
		r.done[s.Name] = make(chan struct{})
	}
	var wg sync.WaitGroup
	for _, s := range steps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.runStep(runCtx, s)
		}()
	}
	wg.Wait()
	cause := context.Cause(runCtx)
	cancel(nil)
	<-renewDone

	wctx, wcancel := writeCtx(ctx)
	defer wcancel()
	if !errors.Is(cause, ErrLeaseLost) {
		if err := o.store.Release(wctx, date, o.opts.Owner); err != nil {
			log.WarnContext(ctx, "release lease", slog.Any("error", err))
		}
	}
	rep, rerr := o.report(wctx, date, r)
	switch {
	case errors.Is(cause, ErrLeaseLost):
		return rep, cause
	case ctx.Err() != nil:
		return rep, ctx.Err()
	case rerr != nil:
		return rep, rerr
	case !rep.Complete:
		var open []string
		for _, s := range rep.Steps {
			if s.State != Done {
				open = append(open, s.Step+"="+string(s.State))
			}
		}
		return rep, fmt.Errorf("%w: %s", ErrIncomplete, strings.Join(open, ", "))
	}
	log.InfoContext(ctx, "end of day complete", slog.Int("not_built", len(rep.NotBuilt)))
	return rep, nil
}

// renew keeps the lease until ctx ends, and cancels the run if it is lost.
func (o *Orchestrator) renew(ctx context.Context, cancel context.CancelCauseFunc, date time.Time, order []string) {
	t := time.NewTicker(o.opts.RenewEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		ok, err := o.store.Acquire(ctx, date, o.opts.Owner, order, o.opts.LeaseTTL)
		if ctx.Err() != nil {
			return
		}
		if err != nil || !ok {
			if err == nil {
				err = errors.New("another orchestrator holds it")
			}
			cancel(fmt.Errorf("%w: renew: %w", ErrLeaseLost, err))
			return
		}
	}
}

// writeCtx is for run-log writes after a step's work: they should land even
// if the run is being stopped, since the work they record happened.
func writeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

func (o *Orchestrator) report(ctx context.Context, date time.Time, r *dagRun) (Report, error) {
	recs, err := o.store.Steps(ctx, date)
	if err != nil {
		return Report{Date: date}, fmt.Errorf("eod: read run log: %w", err)
	}
	rep := Report{Date: date, Steps: recs, Complete: len(recs) > 0}
	for _, s := range recs {
		if s.State != Done {
			rep.Complete = false
		} else if IsNotBuilt(s.Outcome) {
			rep.NotBuilt = append(rep.NotBuilt, s.Step)
		}
	}
	r.mu.Lock()
	for n, oc := range r.outcomes {
		if oc == outBlocked {
			rep.Blocked = append(rep.Blocked, n)
		}
	}
	r.mu.Unlock()
	sort.Strings(rep.Blocked)
	return rep, nil
}

type dagRun struct {
	o      *Orchestrator
	date   time.Time
	log    *slog.Logger
	cancel context.CancelCauseFunc

	recs map[string]StepRecord // as read at the start; read-only
	done map[string]chan struct{}

	mu       sync.Mutex
	results  map[string]string
	outcomes map[string]outcome
}

func (r *dagRun) finish(name string, oc outcome, result string) {
	r.mu.Lock()
	r.outcomes[name] = oc
	if oc == outDone {
		r.results[name] = result
	}
	r.mu.Unlock()
	close(r.done[name])
}

func (r *dagRun) runStep(ctx context.Context, s Step) {
	for _, d := range s.After {
		select {
		case <-r.done[d]:
		case <-ctx.Done():
			r.finish(s.Name, outAborted, "")
			return
		}
	}
	r.mu.Lock()
	blocked := false
	for _, d := range s.After {
		blocked = blocked || r.outcomes[d] != outDone
	}
	r.mu.Unlock()
	if blocked {
		r.finish(s.Name, outBlocked, "")
		return
	}
	rec := r.recs[s.Name]
	switch {
	case rec.State == Done:
		r.finish(s.Name, outDone, rec.Outcome)
		return
	case rec.State == Failed && rec.Permanent:
		r.log.WarnContext(ctx, "step failed permanently earlier; rerun or mark it done", slog.String("step", s.Name), slog.String("error", rec.Error))
		r.finish(s.Name, outFailed, "")
		return
	}
	oc, result := r.execute(ctx, s)
	r.finish(s.Name, oc, result)
}

// storeErr handles a run-log write failure: a lost lease stops the run.
func (r *dagRun) storeErr(ctx context.Context, step string, err error) outcome {
	if errors.Is(err, ErrLeaseLost) {
		r.cancel(fmt.Errorf("%w: writing step %s", ErrLeaseLost, step))
	} else {
		r.log.ErrorContext(ctx, "run log write failed; stopping", slog.String("step", step), slog.Any("error", err))
		r.cancel(fmt.Errorf("eod: run log write for step %s: %w", step, err))
	}
	return outAborted
}

func (r *dagRun) execute(ctx context.Context, s Step) (outcome, string) {
	o := r.o
	log := r.log.With(slog.String("step", s.Name))
	begin := func() (int, error) {
		wctx, cancel := writeCtx(ctx)
		defer cancel()
		return o.store.Begin(wctx, r.date, o.opts.Owner, s.Name)
	}
	attempt, err := begin()
	if err != nil {
		return r.storeErr(ctx, s.Name, err), ""
	}
	failures := 0
	waitStart := time.Now()
	for {
		r.mu.Lock()
		in := Input{Date: r.date, Attempt: attempt, Results: make(map[string]string, len(r.results))}
		for k, v := range r.results {
			in.Results[k] = v
		}
		r.mu.Unlock()

		result, err := o.call(ctx, s, in)
		wctx, wcancel := writeCtx(ctx)
		if err == nil {
			werr := o.store.Finish(wctx, r.date, o.opts.Owner, s.Name, result)
			wcancel()
			if werr != nil {
				return r.storeErr(ctx, s.Name, werr), ""
			}
			log.InfoContext(ctx, "step done", slog.Int("attempt", attempt), slog.String("outcome", truncate(result, 300)))
			return outDone, result
		}
		if ctx.Err() != nil {
			// Stopped mid-step: the log keeps "running", which the next run
			// treats as pending. The step is idempotent, so redoing it is safe.
			wcancel()
			log.WarnContext(ctx, "run stopped during step; the next run redoes it", slog.Any("error", err))
			return outAborted, ""
		}
		var wait time.Duration
		var failNow, permanent bool
		if ny, ok := asNotYet(err); ok {
			if time.Since(waitStart) >= o.opts.MaxWait {
				failNow = true
				err = fmt.Errorf("gave up waiting after %s: %w", o.opts.MaxWait, err)
			}
			wait = ny.after
			if wait <= 0 {
				wait = 30 * time.Second
			}
		} else if IsPermanent(err) {
			failNow, permanent = true, true
		} else {
			failures++
			failNow = failures >= o.opts.MaxAttempts
			wait = backoff(o.opts.Backoff, failures, o.opts.MaxBackoff)
		}
		if failNow {
			werr := o.store.Fail(wctx, r.date, o.opts.Owner, s.Name, err.Error(), permanent)
			wcancel()
			if werr != nil {
				return r.storeErr(ctx, s.Name, werr), ""
			}
			log.ErrorContext(ctx, "step failed", slog.Bool("permanent", permanent), slog.Int("attempt", attempt), slog.Any("error", err))
			return outFailed, ""
		}
		werr := o.store.Retrying(wctx, r.date, o.opts.Owner, s.Name, err.Error())
		wcancel()
		if werr != nil {
			return r.storeErr(ctx, s.Name, werr), ""
		}
		log.InfoContext(ctx, "step will try again", slog.Duration("after", wait), slog.Any("error", err))
		if o.opts.sleep(ctx, wait) != nil {
			return outAborted, ""
		}
		if _, waiting := asNotYet(err); !waiting {
			if attempt, err = begin(); err != nil {
				return r.storeErr(ctx, s.Name, err), ""
			}
		}
	}
}

// call runs one attempt, turning a panic into a permanent error.
func (o *Orchestrator) call(ctx context.Context, s Step, in Input) (result string, err error) {
	if o.opts.AttemptTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.opts.AttemptTimeout)
		defer cancel()
	}
	defer func() {
		if p := recover(); p != nil {
			err = Permanent(fmt.Errorf("step %s panicked: %v\n%s", s.Name, p, debug.Stack()))
		}
	}()
	return s.Run(ctx, in)
}

// backoff is base doubled for each failure after the first, capped at max.
func backoff(base time.Duration, failures int, maxWait time.Duration) time.Duration {
	d := base
	for i := 1; i < failures && d < maxWait; i++ {
		d *= 2
	}
	if d > maxWait {
		d = maxWait
	}
	return d
}
