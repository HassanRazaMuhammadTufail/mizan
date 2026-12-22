package triage

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// Actor is the identity the worker writes as. The database refuses any
// alert change by this actor (MA011): a draft is advice only.
const Actor = "system:aml-triage"

// ErrRejected marks a provider refusal of this particular request (for
// example 400 or 422): retrying the same prompt will not help, so the
// alert version gets a refused draft. Any other non-transient error (bad
// key, no balance) is about the account: the worker stops the pass and
// leaves the alert for later.
var ErrRejected = errors.New("triage: the provider rejected the request")

// Store is what the worker needs from the AML store.
type Store interface {
	PendingTriage(ctx context.Context, id db.Identity, limit int) ([]store.Alert, error)
	TriageEvidence(ctx context.Context, id db.Identity, ids []string) ([]store.EvidenceMovement, error)
	SaveTriageDraft(ctx context.Context, id db.Identity, d store.TriageDraft) (bool, error)
	ReserveTriageCall(ctx context.Context, id db.Identity, day time.Time, maxCalls int32, maxTokens int64) (bool, error)
	AddTriageTokens(ctx context.Context, id db.Identity, day time.Time, tokens int64) error
}

// Options configures a Worker. Zero durations and counts take the
// defaults in brackets.
type Options struct {
	Store    Store
	Model    Model
	Identity db.Identity // Actor must be triage.Actor

	Batch       int           // alerts per pass [20]
	Interval    time.Duration // wait between passes [30s]
	CallTimeout time.Duration // per model call [30s]
	Retries     int           // extra attempts on a transient error [2]; -1 for none
	Backoff     time.Duration // first retry wait, doubling [1s]
	MaxBackoff  time.Duration // [20s]
	MaxTokens   int           // completion cap per call [1024]

	BreakerThreshold int           // failures in a row that open the breaker [5]
	BreakerCooldown  time.Duration // [2m]

	// Daily caps, per UTC day, across restarts and replicas. Required.
	DailyCalls  int32
	DailyTokens int64

	Now    func() time.Time                                 // [time.Now]
	Sleep  func(ctx context.Context, d time.Duration) error // [a timer]
	Logger *slog.Logger

	// TracerProvider, if set, traces each alert (a trace of its own) and
	// each model call under it. Nil is off.
	TracerProvider trace.TracerProvider
}

// Worker drafts triage for alerts.
type Worker struct {
	o       Options
	breaker *Breaker
	log     *slog.Logger
}

// Stats is what one pass did.
type Stats struct {
	Drafted, Refused, Deferred int
	// Stopped says why the pass ended early: "budget", "breaker",
	// "provider" (an account-level error), or "".
	Stopped string
}

// New checks o and returns a Worker.
func New(o Options) (*Worker, error) {
	if o.Store == nil || o.Model == nil {
		return nil, errors.New("triage: a store and a model are required")
	}
	if err := o.Identity.Validate(); err != nil {
		return nil, err
	}
	if o.Identity.Actor != Actor {
		return nil, fmt.Errorf("triage: the worker writes as %s", Actor)
	}
	if o.DailyCalls < 1 || o.DailyTokens < 1 {
		return nil, errors.New("triage: daily call and token caps are required")
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	if o.Batch <= 0 {
		o.Batch = 20
	}
	def(&o.Interval, 30*time.Second)
	def(&o.CallTimeout, 30*time.Second)
	def(&o.Backoff, time.Second)
	def(&o.MaxBackoff, 20*time.Second)
	def(&o.BreakerCooldown, 2*time.Minute)
	switch {
	case o.Retries == 0:
		o.Retries = 2
	case o.Retries < 0:
		o.Retries = 0
	}
	if o.MaxTokens <= 0 {
		o.MaxTokens = 1024
	}
	if o.BreakerThreshold <= 0 {
		o.BreakerThreshold = 5
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = sleep
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Worker{o: o, log: o.Logger,
		breaker: &Breaker{Threshold: o.BreakerThreshold, Cooldown: o.BreakerCooldown, Now: o.Now}}, nil
}

// Breaker is the worker's circuit breaker, for health reporting.
func (w *Worker) Breaker() *Breaker { return w.breaker }

// Run drafts until ctx ends, one pass every Interval (at once after a full
// pass).
func (w *Worker) Run(ctx context.Context) error {
	for {
		st, err := w.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			w.log.ErrorContext(ctx, "triage: pass failed", "err", err)
		}
		if st.Stopped != "" {
			w.log.WarnContext(ctx, "triage: pass stopped early", "why", st.Stopped, "drafted", st.Drafted,
				"refused", st.Refused)
		}
		wait := w.o.Interval
		if err == nil && st.Stopped == "" && st.Drafted+st.Refused == w.o.Batch {
			wait = 0
		}
		if err := w.o.Sleep(ctx, wait); err != nil {
			return nil
		}
	}
}

// errStop ends a pass early; the alert stays pending.
type errStop struct{ why string }

func (e errStop) Error() string { return "triage: stopped: " + e.why }

// RunOnce triages up to Batch pending alerts.
func (w *Worker) RunOnce(ctx context.Context) (Stats, error) {
	var st Stats
	alerts, err := w.o.Store.PendingTriage(ctx, w.o.Identity, w.o.Batch)
	if err != nil {
		return st, err
	}
	for _, a := range alerts {
		if ctx.Err() != nil {
			return st, ctx.Err()
		}
		actx, end := w.startAlert(ctx, a)
		outcome, err := w.triage(actx, a)
		end(outcome, err)
		var stop errStop
		switch {
		case errors.As(err, &stop):
			st.Deferred++
			st.Stopped = stop.why
			return st, nil
		case errors.Is(err, ErrTransient):
			st.Deferred++
			w.log.WarnContext(actx, "triage: model unavailable; alert left for the next pass",
				"alert_id", a.ID, "version", a.Version)
			continue
		case err != nil:
			return st, err
		}
		switch outcome {
		case store.TriageDrafted:
			st.Drafted++
		case store.TriageRefused:
			st.Refused++
		}
	}
	return st, nil
}

// triage drafts one alert version. It returns the outcome stored, "" if
// another worker stored one first, an errStop or a transient error to leave
// the alert for later, or another error.
func (w *Worker) triage(ctx context.Context, a store.Alert) (store.TriageOutcome, error) {
	d := store.TriageDraft{AlertID: a.ID, AlertVersion: a.Version, Model: w.o.Model.Name(), PromptVersion: PromptVersion}
	ms, err := w.o.Store.TriageEvidence(ctx, w.o.Identity, a.EvidenceIds)
	if err != nil {
		return "", err
	}
	p, err := BuildPrompt(a, ms, w.o.MaxTokens)
	switch {
	case errors.Is(err, ErrUnknownRule):
		return w.refuse(ctx, d, RefuseUnknownRule)
	case err != nil:
		return "", err
	}
	d.PromptSHA256, d.Refs = p.SHA256, p.Refs
	if err := CheckPrompt(p); err != nil {
		w.log.ErrorContext(ctx, "triage: prompt refused by the PII guard; nothing sent", "alert_id", a.ID,
			"version", a.Version, "err", err)
		return w.refuse(ctx, d, RefusePromptGuard)
	}

	resp, attempts, latency, err := w.call(ctx, p.Request)
	d.Attempts, d.Latency = attempts, latency
	switch {
	case errors.Is(err, ErrRejected):
		w.breaker.Success() // the provider answered; this prompt is the problem
		return w.refuse(ctx, d, RefuseModelError)
	case err != nil:
		return "", err
	}
	sum := sha256.Sum256([]byte(resp.Content))
	d.ResponseSHA256 = sum[:]
	d.PromptTokens, d.CompletionTokens = resp.PromptTokens, resp.CompletionTokens
	draft, err := Validate(resp, p)
	var refusal RefusalError
	if errors.As(err, &refusal) {
		w.log.WarnContext(ctx, "triage: answer refused", "alert_id", a.ID, "version", a.Version, "code", refusal.Code)
		return w.refuse(ctx, d, refusal.Code)
	}
	if err != nil {
		return "", err
	}
	d.Outcome = store.TriageDrafted
	d.RiskLevel, d.RecommendedAction, d.Confidence = draft.RiskLevel, draft.RecommendedAction, draft.Confidence
	d.Rationale = draft.Rationale(p)
	return w.save(ctx, d)
}

func (w *Worker) refuse(ctx context.Context, d store.TriageDraft, code string) (store.TriageOutcome, error) {
	d.Outcome, d.RefusalCode = store.TriageRefused, code
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(otel.AttrTriageCode, code))
	return w.save(ctx, d)
}

func (w *Worker) save(ctx context.Context, d store.TriageDraft) (store.TriageOutcome, error) {
	ok, err := w.o.Store.SaveTriageDraft(ctx, w.o.Identity, d)
	if err != nil || !ok {
		return "", err
	}
	w.log.InfoContext(ctx, "triage: draft stored", "alert_id", d.AlertID, "version", d.AlertVersion,
		"outcome", string(d.Outcome), "code", d.RefusalCode, "attempts", d.Attempts,
		"latency_ms", d.Latency.Milliseconds(), "prompt_tokens", d.PromptTokens, "completion_tokens", d.CompletionTokens)
	return d.Outcome, nil
}

// call runs the request with the breaker, the daily budget, a timeout per
// attempt and retries with exponential backoff on transient errors. Every
// attempt is counted against the budget before it is made.
func (w *Worker) call(ctx context.Context, r Request) (Response, int, time.Duration, error) {
	var last error
	var latency time.Duration
	attempts := 0
	for attempt := 0; attempt <= w.o.Retries; attempt++ {
		if attempt > 0 {
			wait := min(w.o.Backoff<<(attempt-1), w.o.MaxBackoff)
			if err := w.o.Sleep(ctx, wait); err != nil {
				return Response{}, attempts, latency, err
			}
		}
		if !w.breaker.Allow() {
			return Response{}, attempts, latency, errStop{"breaker"}
		}
		day := w.o.Now().UTC()
		ok, err := w.o.Store.ReserveTriageCall(ctx, w.o.Identity, day, w.o.DailyCalls, w.o.DailyTokens)
		if err != nil {
			w.breaker.abort()
			return Response{}, attempts, latency, err
		}
		if !ok {
			w.breaker.abort()
			return Response{}, attempts, latency, errStop{"budget"}
		}
		attempts++
		cctx, cancel := context.WithTimeout(ctx, w.o.CallTimeout)
		start := w.o.Now()
		resp, err := w.complete(cctx, r)
		latency = w.o.Now().Sub(start)
		timedOut := errors.Is(cctx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil {
			w.breaker.Success()
			if used := int64(resp.PromptTokens + resp.CompletionTokens); used > 0 {
				if err := w.o.Store.AddTriageTokens(ctx, w.o.Identity, day, used); err != nil {
					return Response{}, attempts, latency, err
				}
			}
			return resp, attempts, latency, nil
		}
		if ctx.Err() != nil {
			return Response{}, attempts, latency, ctx.Err()
		}
		if errors.Is(err, ErrRejected) {
			return Response{}, attempts, latency, err
		}
		if !errors.Is(err, ErrTransient) && !timedOut {
			w.breaker.Failure()
			w.log.ErrorContext(ctx, "triage: model provider error", "model", w.o.Model.Name(), "err", err)
			return Response{}, attempts, latency, errStop{"provider"}
		}
		last = err
	}
	w.breaker.Failure()
	if !errors.Is(last, ErrTransient) {
		last = Transient(last)
	}
	return Response{}, attempts, latency, last
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
