// Package worker runs the ledger's background jobs: hold expiry, hot-account
// balance deltas and the business-day close.
//
// Each job ticks on its own interval. Every write a job makes goes through
// db.WithIdentity as service "ledger", actor "system:<job name>", so the
// schema's identity rules (ML017) apply to the workers like to any caller.
// A failing job backs off exponentially; a panicking job is counted as a
// failure, not a crash.
//
// Several processes may run the same jobs at once. Safety comes from the
// database, not from this package: see each job for how.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Service is the identity service every job writes as.
const Service = "ledger"

// Job is one kind of background work.
type Job interface {
	// Name is the job's identity suffix (actor "system:<name>") and its
	// metrics prefix. Lower case, digits and '-'.
	Name() string
	// Interval is the time between ticks when the last tick succeeded.
	Interval() time.Duration
	// Tick does one round of work. It returns when the round is done or
	// env says the runner is stopping.
	Tick(ctx context.Context, env Env) error
}

// waker is implemented by jobs that can ask for an early tick.
type waker interface {
	wake() <-chan struct{}
}

// Env is what a tick gets from the runner.
type Env struct {
	// Pool is for reads, which need no identity, and for helpers that open
	// their own transactions (the seal signer).
	Pool *pgxpool.Pool
	// InTx runs fn in one transaction that carries the job's identity.
	InTx func(ctx context.Context, fn func(pgx.Tx) error) error
	// Metrics records what the job did.
	Metrics *Metrics
	// Log is the runner's logger, tagged with the job's name.
	Log *slog.Logger

	stopping <-chan struct{}
}

// Stopping reports whether the runner was asked to stop. A job that loops
// over several calls checks it between calls and returns early.
func (e Env) Stopping() bool {
	select {
	case <-e.stopping:
		return true
	default:
		return false
	}
}

// Options configures a Runner.
type Options struct {
	Logger  *slog.Logger // default: discard
	Metrics *Metrics     // default: a new, unpublished set
	// Grace is how long an in-flight call may run on after the runner is
	// told to stop. When it runs out the call's context is cancelled, pgx
	// cancels the query and the transaction rolls back, so the work is
	// abandoned whole and the next run redoes it. Zero abandons at once.
	Grace time.Duration
	// MaxBackoff caps the wait after repeated failures. Default 5 minutes.
	MaxBackoff time.Duration
}

// Runner runs jobs until its context is cancelled.
type Runner struct {
	pool    *pgxpool.Pool
	jobs    []Job
	log     *slog.Logger
	metrics *Metrics
	grace   time.Duration
	maxWait time.Duration

	// identity is how a job's identity is built. Tests replace it to prove
	// that a job without one fails loudly.
	identity func(job string) db.Identity
}

// NewRunner returns a Runner for jobs over pool, which must be connected as
// a member of mizan_ledger_app. Job names must be unique.
func NewRunner(pool *pgxpool.Pool, o Options, jobs ...Job) (*Runner, error) {
	if pool == nil {
		return nil, errors.New("worker: nil pool")
	}
	return newRunner(pool, o, jobs...)
}

func newRunner(pool *pgxpool.Pool, o Options, jobs ...Job) (*Runner, error) {
	seen := map[string]bool{}
	for _, j := range jobs {
		if j == nil {
			return nil, errors.New("worker: nil job")
		}
		n := j.Name()
		if !validName(n) {
			return nil, fmt.Errorf("worker: invalid job name %q", n)
		}
		if seen[n] {
			return nil, fmt.Errorf("worker: duplicate job %q", n)
		}
		seen[n] = true
		if j.Interval() <= 0 {
			return nil, fmt.Errorf("worker: job %q has no interval", n)
		}
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Metrics == nil {
		o.Metrics = NewMetrics()
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 5 * time.Minute
	}
	return &Runner{
		pool: pool, jobs: jobs, log: o.Logger, metrics: o.Metrics,
		grace: o.Grace, maxWait: o.MaxBackoff,
		identity: func(job string) db.Identity { return db.Identity{Service: Service, Actor: "system:" + job} },
	}, nil
}

// validName matches what ledger.current_identity() accepts after "system:".
func validName(n string) bool {
	if n == "" || len(n) > 64 {
		return false
	}
	for _, c := range n {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// Metrics returns the runner's metrics.
func (r *Runner) Metrics() *Metrics { return r.metrics }

// Run ticks every job until ctx is cancelled, then waits for in-flight
// ticks (see Options.Grace) and returns nil. Each job's first tick is
// immediate.
func (r *Runner) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, j := range r.jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.loop(ctx, j)
		}()
	}
	wg.Wait()
	return nil
}

func (r *Runner) loop(ctx context.Context, j Job) {
	var wake <-chan struct{}
	if w, ok := j.(waker); ok {
		wake = w.wake()
	}
	failures := 0
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err := r.RunOnce(ctx, j); err != nil {
			failures++
		} else {
			failures = 0
		}
		timer.Reset(backoff(j.Interval(), failures, r.maxWait))
	}
}

// backoff is the wait before the next tick: the interval after a success,
// doubling with each consecutive failure up to max.
func backoff(interval time.Duration, failures int, maxWait time.Duration) time.Duration {
	d := interval
	for i := 0; i < failures && d < maxWait; i++ {
		d *= 2
	}
	if failures > 0 && d > maxWait {
		d = maxWait
	}
	return d
}

// RunOnce runs one tick of j now, records the outcome in the metrics and
// logs a failure. It is what Run calls on every tick; an operator command
// can call it directly. A panic in the job is returned as an error.
func (r *Runner) RunOnce(ctx context.Context, j Job) (err error) {
	name := j.Name()
	log := r.log.With(slog.String("job", name))
	callCtx, cancel := graceful(ctx, r.grace)
	defer cancel()

	id := r.identity(name)
	env := Env{
		Pool: r.pool,
		InTx: func(c context.Context, fn func(pgx.Tx) error) error {
			return db.WithIdentity(c, r.pool, id, fn)
		},
		Metrics:  r.metrics,
		Log:      log,
		stopping: ctx.Done(),
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("worker: job %s panicked: %v\n%s", name, p, debug.Stack())
		}
		now := time.Now()
		r.metrics.add(name, "runs", 1)
		if err != nil {
			r.metrics.add(name, "errors", 1)
			r.metrics.set(name, "last_error_unix", now.Unix())
			if ctx.Err() != nil {
				log.WarnContext(ctx, "job stopped mid-tick; its open transaction was rolled back", slog.Any("error", err))
			} else {
				log.ErrorContext(ctx, "job failed", slog.Any("error", err))
			}
			return
		}
		r.metrics.set(name, "last_success_unix", now.Unix())
	}()
	return j.Tick(callCtx, env)
}

// graceful returns a context that outlives parent by grace: work already
// running when parent is cancelled may finish, but no longer than that.
func graceful(parent context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() {
		if grace <= 0 {
			cancel()
			return
		}
		t := time.AfterFunc(grace, cancel)
		context.AfterFunc(ctx, func() { t.Stop() })
	})
	return ctx, func() { stop(); cancel() }
}
