// Package engine runs the AML rules (internal/aml/rules) over the movements
// the consumer stores, and keeps the alert store in step with the rules'
// output.
//
// # Order
//
// The rules need a time-ordered stream; Kafka gives order only within a
// partition, and payments are keyed by payment id, so one customer's
// movements arrive on several partitions in any interleaving. The consumer
// therefore only stores movements (pending) and the latest time it has seen
// per partition. The engine evaluates pending movements in (occurred_at, id)
// order up to a watermark, worked out per partition from what the consumer
// stored (the latest time, and when it last stored anything) and from
// Options.Lag, the consumer group's lag as the broker reports it:
//
//   - a partition that is behind (lag above zero, or unknown) holds the
//     watermark at its latest time less Options.Slack, however long it has
//     been silent: silence there means a slow consumer, not an idle
//     partition. One that is behind and has stored nothing yet holds
//     everything back.
//   - a partition that is caught up (lag zero) holds it the same way only
//     while it stored something within Options.Quiet; after that it is idle
//     and holds nothing.
//   - when no partition holds it, everything pending is evaluated.
//
// A movement that still arrives behind the engine (its (occurred_at, id)
// at or before the cursor) is marked late: stored, counted and logged,
// never evaluated. With the lag rule that takes a producer whose clock or
// commit order is off by more than the slack.
//
// # State
//
// The engine's memory (windows, open alerts, the ring graph) is not stored.
// The cursor row says how many movements were evaluated; an engine whose
// own count differs (it has just started, another instance evaluated, or
// its last transaction rolled back after its memory changed) replays every
// evaluated movement in the same order before it evaluates anything new.
// The rules are deterministic, so the replay rebuilds exactly the state that
// produced the stored alerts, alert ids included; the replay's own alert
// updates are discarded, because they are already stored.
//
// Evaluating a batch, marking its movements, moving the cursor and
// upserting the alerts it raised or extended is one transaction that holds
// the cursor row locked, so two engines never evaluate at once. Run one;
// a second is safe but replays whenever the other has moved.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Defaults of Options.
const (
	DefaultBatch    = 500
	DefaultInterval = 500 * time.Millisecond
	DefaultSlack    = 5 * time.Second
	DefaultQuiet    = 2 * time.Second
	replayPage      = 5000
)

// farFuture is the watermark when no partition holds it back.
var farFuture = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// Options configures an Engine.
type Options struct {
	Store    *store.Store
	Rules    rules.Config
	Identity db.Identity // the engine's own (system:) identity
	Batch    int
	Interval time.Duration // wait when there is nothing to evaluate
	Slack    time.Duration
	Quiet    time.Duration
	// Lag reports how far the consumer group is behind on each partition
	// (consumer.Lag). Nil counts every partition as caught up, which is
	// only right for tests that write movements directly.
	Lag    LagSource
	Logger *slog.Logger
}

// Partition names one partition of a consumed topic.
type Partition struct {
	Topic     string
	Partition int32
}

// LagSource reports, per partition, how many records the consumer group
// has not yet applied. A partition it leaves out counts as behind.
type LagSource interface {
	Lag(ctx context.Context) (map[Partition]int64, error)
}

// Stats counts what this engine did.
type Stats struct {
	Evaluated, Late, Replayed, Rebuilds, AlertsWritten int64
}

// Engine evaluates pending movements. It is not safe for concurrent use;
// run it with Run.
type Engine struct {
	o     Options
	log   *slog.Logger
	rules *rules.Engine // nil: rebuild before the next batch
	count int64         // movements the rules have seen, as the cursor counts them
	mu    sync.Mutex    // guards st, which Stats reads from other goroutines
	st    Stats
}

// New checks o and returns an engine.
func New(o Options) (*Engine, error) {
	if o.Store == nil {
		return nil, errors.New("engine: a store is required")
	}
	if err := o.Identity.Validate(); err != nil {
		return nil, err
	}
	if err := o.Rules.Validate(); err != nil {
		return nil, err
	}
	if o.Batch <= 0 {
		o.Batch = DefaultBatch
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Slack < 0 {
		return nil, errors.New("engine: slack must not be negative")
	}
	if o.Quiet <= 0 {
		o.Quiet = DefaultQuiet
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Engine{o: o, log: o.Logger.With("component", "aml-engine")}, nil
}

// Stats returns this engine's counters. Safe to call while Run runs.
func (e *Engine) Stats() Stats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.st
}

func (e *Engine) add(d Stats) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.st.Evaluated += d.Evaluated
	e.st.Late += d.Late
	e.st.Replayed += d.Replayed
	e.st.Rebuilds += d.Rebuilds
	e.st.AlertsWritten += d.AlertsWritten
}

// Run evaluates until ctx ends. Errors are logged and retried after
// Interval; it returns nil when ctx ends.
func (e *Engine) Run(ctx context.Context) error {
	for {
		n, err := e.Step(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			e.log.Warn("aml engine: batch failed; retrying", "err", err)
		}
		if n > 0 && err == nil {
			continue
		}
		t := time.NewTimer(e.o.Interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// Step evaluates one batch and returns how many movements it finished
// (evaluated or late).
func (e *Engine) Step(ctx context.Context) (int, error) {
	var done int
	var pending Stats
	var count int64
	// The lag is read before the transaction: an offset the group has
	// committed covers movements whose transactions committed before it,
	// so the progress read below already includes them.
	var lag map[Partition]int64
	if e.o.Lag != nil {
		var err error
		if lag, err = e.o.Lag.Lag(ctx); err != nil {
			return 0, fmt.Errorf("engine: consumer lag: %w", err)
		}
	}
	err := e.o.Store.Engine(ctx, e.o.Identity, func(et *store.EngineTx) error {
		done, pending, count = 0, Stats{}, 0
		cur, err := et.LockCursor(ctx)
		if err != nil {
			return err
		}
		if e.rules == nil || e.count != cur.Evaluated {
			if err := e.rebuild(ctx, et, cur); err != nil {
				return err
			}
			pending.Rebuilds++
		}
		prog, now, err := et.Progress(ctx)
		if err != nil {
			return err
		}
		wm, ok := Watermark(prog, lag, e.o.Lag == nil, now, e.o.Slack, e.o.Quiet)
		if !ok {
			return nil
		}
		ms, err := et.Pending(ctx, wm, e.o.Batch)
		if err != nil || len(ms) == 0 {
			return err
		}
		var evaluated, late []string
		var book rules.Book
		for _, m := range ms {
			if cur.Before(m.OccurredAt, m.ID) {
				late = append(late, m.ID)
				e.log.Warn("aml engine: movement arrived behind the engine; kept, not evaluated",
					"movement_id", m.ID, "occurred_at", m.OccurredAt, "cursor_at", cur.LastAt)
				continue
			}
			us, err := e.rules.Process(Event(m))
			if err != nil {
				// The schema's checks make this unreachable; refuse the
				// batch rather than skip silently.
				return fmt.Errorf("engine: movement %s: %w", m.ID, err)
			}
			book.Apply(us)
			evaluated = append(evaluated, m.ID)
			cur.Evaluated++
			cur.LastAt, cur.LastID = m.OccurredAt, m.ID
		}
		if err := et.SetState(ctx, evaluated, store.MovementEvaluated); err != nil {
			return err
		}
		if err := et.SetState(ctx, late, store.MovementLate); err != nil {
			return err
		}
		if len(evaluated) > 0 {
			if err := et.AdvanceCursor(ctx, cur); err != nil {
				return err
			}
		}
		for _, a := range book.Alerts() {
			changed, err := et.UpsertAlert(ctx, NewAlert(a))
			if err != nil {
				return fmt.Errorf("engine: alert %s: %w", a.ID, err)
			}
			if changed {
				pending.AlertsWritten++
			}
		}
		done, count = len(ms), cur.Evaluated
		pending.Evaluated, pending.Late = int64(len(evaluated)), int64(len(late))
		return nil
	})
	if err != nil {
		// The rules may have seen movements that did not commit.
		e.rules = nil
		return 0, err
	}
	if done > 0 {
		e.count = count
	}
	e.add(pending)
	return done, nil
}

// rebuild replays every evaluated movement into a fresh rules engine.
func (e *Engine) rebuild(ctx context.Context, et *store.EngineTx, cur store.Cursor) error {
	start := time.Now()
	r, err := rules.New(e.o.Rules)
	if err != nil {
		return err
	}
	n, err := et.Replay(ctx, replayPage, func(m store.Movement) error {
		_, err := r.Process(Event(m))
		return err
	})
	if err != nil {
		return err
	}
	if n != cur.Evaluated {
		return fmt.Errorf("engine: replayed %d movements but the cursor counts %d", n, cur.Evaluated)
	}
	e.rules, e.count = r, n
	e.add(Stats{Replayed: n})
	e.log.Info("aml engine: state rebuilt by replay", "movements", n, "took", time.Since(start).Round(time.Millisecond))
	return nil
}

// Watermark is how far the engine may evaluate, given each partition's
// progress, the group's lag per partition and the database clock (see the
// package comment). With allCaughtUp the lag map is ignored and every
// partition counts as caught up. ok is false when nothing may be evaluated.
//
// The partitions considered are those with progress and those in lag
// (every partition of the topics, from the broker's metadata).
func Watermark(prog []store.Progress, lag map[Partition]int64, allCaughtUp bool, now time.Time, slack, quiet time.Duration) (time.Time, bool) {
	type seen struct {
		max, updated time.Time
	}
	progress := map[Partition]seen{}
	for _, p := range prog {
		k := Partition{p.Topic, p.Partition}
		s, ok := progress[k]
		// Rows of other groups on the same partition: keep the earliest
		// latest time and the latest update.
		if !ok || p.MaxOccurredAt.Before(s.max) {
			s.max = p.MaxOccurredAt
		}
		if p.UpdatedAt.After(s.updated) {
			s.updated = p.UpdatedAt
		}
		progress[k] = s
	}
	parts := map[Partition]bool{}
	for k := range progress {
		parts[k] = true
	}
	if !allCaughtUp {
		for k := range lag {
			parts[k] = true
		}
	}
	var wm time.Time
	held := false
	hold := func(t time.Time) {
		if !held || t.Before(wm) {
			wm = t
		}
		held = true
	}
	for k := range parts {
		s, stored := progress[k]
		l, known := lag[k]
		behind := !allCaughtUp && (!known || l > 0)
		switch {
		case behind && !stored:
			return time.Time{}, false
		case behind:
			hold(s.max)
		case stored && now.Sub(s.updated) < quiet:
			hold(s.max)
		}
	}
	if !held {
		if len(parts) == 0 {
			return time.Time{}, false
		}
		return farFuture, true
	}
	return wm.Add(-slack), true
}

// Event maps a stored movement to the rules' event. Account and
// counterparty references stand in for IBANs: the rules only compare them.
func Event(m store.Movement) rules.Event {
	ev := rules.Event{ID: m.ID, CustomerID: m.CustomerID, AccountIBAN: m.AccountRef, TS: m.OccurredAt,
		AmountMinor: m.AmountMinor, CounterpartyIBAN: m.CounterpartyRef, PayeeID: m.PayeeID,
		PayeeCreatedAt: m.PayeeCreatedAt}
	if m.Direction == store.In {
		ev.Direction = rules.In
	} else {
		ev.Direction = rules.Out
	}
	switch m.Channel {
	case store.ChannelPayroll:
		ev.Channel = rules.ChannelPayroll
	case store.ChannelCard:
		ev.Channel = rules.ChannelCard
	default:
		ev.Channel = rules.ChannelTransfer
	}
	return ev
}

// NewAlert maps a rules alert to the row the store upserts.
func NewAlert(a rules.Alert) store.NewAlert {
	return store.NewAlert{ID: a.ID, Rule: a.Rule, CustomerID: a.CustomerID, CustomerIds: a.Customers,
		WindowStart: a.Start, WindowEnd: a.End, EvidenceIds: a.EventIDs, EvidenceTruncated: a.Truncated,
		Reason: a.Reason, Version: int32(a.Version)} // #nosec G115 -- versions count extensions
}
