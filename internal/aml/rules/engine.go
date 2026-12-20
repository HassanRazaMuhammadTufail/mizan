// Package rules is a streaming, deterministic AML rules engine. It consumes a
// time-ordered stream of transaction Events and raises Alerts: structuring,
// rapid in-and-out to a new payee, velocity, round-amount rings and dormant
// reactivation. Thresholds are in Config.
//
// One alert per pattern. A pattern instance is a customer, a rule and a time
// window. A new hit of the same rule for the same customer belongs to the
// open alert, and extends it, when the hit's look-back window overlaps the
// alert's window: hit.End - gap <= alert.End, with gap per rule (see
// Config.mergeGap). Only a hit after a longer silence starts a new alert. For
// a ring the key is any member customer. Alert ids are derived from the rule,
// the lead customer and the first evidence event, so they are stable.
//
// Replays are idempotent. Per customer the engine remembers the last event
// time and the ids at that instant; an event at or before that watermark is
// ignored, so feeding the same stream twice (even to the same engine) changes
// nothing. A late event (older than the watermark) is dropped too, so the
// stream must be time-ordered per customer, and globally for ring detection.
//
// State is bounded: per customer per rule a window slice capped at
// MaxWindowEvents; a ring hop graph capped at Ring.MaxEdges; a customer idle
// for Retention loses its windows and keeps only its last-activity time (one
// small record per customer ever seen, plus one per account IBAN).
//
// Alerts carry ids only (rule, customer, event ids), never names.
package rules

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// Direction of an event relative to the customer's account.
type Direction uint8

// Directions.
const (
	In Direction = iota + 1
	Out
)

// Channels used by the rules.
const (
	ChannelTransfer = "transfer"
	ChannelCard     = "card"
	ChannelPayroll  = "payroll"
)

// Event is one transaction on a customer's account. It holds no names.
type Event struct {
	ID          string
	CustomerID  string
	AccountIBAN string // own account; needed for ring detection
	TS          time.Time
	Direction   Direction
	AmountMinor int64
	Channel     string // ChannelTransfer, ChannelCard or ChannelPayroll
	// CounterpartyIBAN is the other side of a transfer.
	CounterpartyIBAN string
	// PayeeID and PayeeCreatedAt describe the saved beneficiary of an outbound
	// transfer; PayeeCreatedAt is zero when unknown (the payee is then not new).
	PayeeID        string
	PayeeCreatedAt time.Time
}

// Alert is one pattern instance. Updates to an open alert keep its ID.
type Alert struct {
	ID         string
	Rule       string
	CustomerID string   // lead customer; for a ring, the smallest member id
	Customers  []string // all customers involved, sorted; includes CustomerID
	Start, End time.Time
	EventIDs   []string // trigger events, in arrival order, capped at MaxEvidence
	Truncated  bool     // more evidence than MaxEvidence existed
	Reason     string
	Version    int // 1 when raised, +1 per extension
}

// Update reports an alert raised or extended by one event.
type Update struct {
	Alert   Alert
	Created bool
}

// Stats counts what the engine has seen and holds.
type Stats struct {
	Events, Duplicates, Invalid, Alerts, Extensions int
	Customers, Quiet, OpenAlerts, RingEdges         int
}

type ref struct {
	ts  time.Time
	id  string
	amt int64
}

type outRef struct {
	ref
	payee string
}

type dayCount struct {
	day int64
	n   int
}

type episode struct {
	start, end time.Time
	in, out    int64
	ids        []string
}

type custState struct {
	lastTS  time.Time
	lastIDs []string
	struc   []ref
	ins     []ref
	outs    []outRef
	recent  []ref
	days    []dayCount
	first   int64
	ep      *episode
}

type openKey struct{ rule, customer string }

type openAlert struct {
	a    Alert
	seen map[string]struct{}
}

type hit struct {
	rule       string
	customers  []string // sorted; customers[0] is the lead
	start, end time.Time
	events     []string
	reason     string
}

// Engine evaluates the rules over a stream. It is not safe for concurrent use.
type Engine struct {
	cfg       Config
	custs     map[string]*custState
	quiet     map[string]time.Time
	open      map[openKey]*openAlert
	ring      ringGraph
	now       time.Time
	lastSweep time.Time
	st        Stats
}

// New builds an engine, validating the configuration.
func New(cfg Config) (*Engine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Engine{cfg: cfg, custs: map[string]*custState{}, quiet: map[string]time.Time{},
		open: map[openKey]*openAlert{}, ring: newRingGraph()}, nil
}

// Stats returns counters and current state sizes.
func (e *Engine) Stats() Stats {
	s := e.st
	s.Customers, s.Quiet, s.OpenAlerts, s.RingEdges = len(e.custs), len(e.quiet), len(e.open), e.ring.size()
	return s
}

var errInvalid = errors.New("invalid event")

func (ev *Event) validate() error {
	switch {
	case ev.ID == "" || ev.CustomerID == "" || ev.TS.IsZero():
		return fmt.Errorf("%w: id, customer and time are required", errInvalid)
	case ev.Direction != In && ev.Direction != Out:
		return fmt.Errorf("%w: direction", errInvalid)
	case ev.AmountMinor <= 0:
		return fmt.Errorf("%w: amount must be positive", errInvalid)
	}
	return nil
}

// Process evaluates one event and returns the alerts it raised or extended.
func (e *Engine) Process(ev Event) ([]Update, error) {
	if err := ev.validate(); err != nil {
		e.st.Invalid++
		return nil, err
	}
	cs := e.state(ev.CustomerID)
	if ev.TS.Before(cs.lastTS) || (ev.TS.Equal(cs.lastTS) && contains(cs.lastIDs, ev.ID)) {
		e.st.Duplicates++
		return nil, nil
	}
	e.st.Events++
	prev := cs.lastTS
	if ev.TS.Equal(cs.lastTS) {
		cs.lastIDs = append(cs.lastIDs, ev.ID)
	} else {
		cs.lastTS, cs.lastIDs = ev.TS, append(cs.lastIDs[:0], ev.ID)
	}
	if ev.TS.After(e.now) {
		e.now = ev.TS
	}
	var out []Update
	for _, h := range [...]*hit{
		e.structuring(cs, &ev), e.rapidInOut(cs, &ev), e.velocity(cs, &ev),
		e.ringRule(&ev), e.dormant(cs, &ev, prev),
	} {
		if h != nil {
			out = append(out, e.emit(h))
		}
	}
	e.sweep()
	return out, nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func (e *Engine) state(id string) *custState {
	if cs, ok := e.custs[id]; ok {
		return cs
	}
	cs := &custState{}
	if t, ok := e.quiet[id]; ok {
		cs.lastTS = t
		delete(e.quiet, id)
	}
	e.custs[id] = cs
	return cs
}

// sweep evicts idle customers and closed alerts, at most once per SweepEvery.
func (e *Engine) sweep() {
	if e.now.Sub(e.lastSweep) < e.cfg.SweepEvery {
		return
	}
	e.lastSweep = e.now
	for id, cs := range e.custs {
		if e.now.Sub(cs.lastTS) > e.cfg.Retention {
			e.quiet[id] = cs.lastTS
			delete(e.custs, id)
		}
	}
	for k, oa := range e.open {
		if e.now.Sub(oa.a.End) > e.cfg.mergeGap(oa.a.Rule) {
			delete(e.open, k)
		}
	}
	e.ring.evict(e.now.Add(-e.cfg.Ring.Window))
}

// emit applies a hit to the open alert of its pattern instance, or raises one.
func (e *Engine) emit(h *hit) Update {
	gap := e.cfg.mergeGap(h.rule)
	var oa *openAlert
	for _, c := range h.customers {
		if o := e.open[openKey{h.rule, c}]; o != nil && !h.end.Add(-gap).After(o.a.End) {
			if oa == nil || o.a.Start.Before(oa.a.Start) {
				oa = o
			}
		}
	}
	created := oa == nil
	if created {
		oa = &openAlert{seen: map[string]struct{}{}}
		oa.a = Alert{Rule: h.rule, CustomerID: h.customers[0], Start: h.start,
			ID: h.rule + ":" + h.customers[0] + ":" + h.events[0]}
		e.st.Alerts++
	} else {
		e.st.Extensions++
	}
	a := &oa.a
	if h.end.After(a.End) {
		a.End = h.end
	}
	if h.start.Before(a.Start) {
		a.Start = h.start
	}
	for _, id := range h.events {
		if _, ok := oa.seen[id]; ok {
			continue
		}
		if len(a.EventIDs) >= e.cfg.MaxEvidence {
			a.Truncated = true
			continue
		}
		oa.seen[id] = struct{}{}
		a.EventIDs = append(a.EventIDs, id)
	}
	for _, c := range h.customers {
		if !contains(a.Customers, c) {
			a.Customers = append(a.Customers, c)
		}
		e.open[openKey{h.rule, c}] = oa
	}
	sort.Strings(a.Customers)
	a.Reason = h.reason
	a.Version++
	cp := *a
	cp.Customers = append([]string(nil), a.Customers...)
	cp.EventIDs = append([]string(nil), a.EventIDs...)
	return Update{Alert: cp, Created: created}
}

// Book keeps the latest version of every alert seen in updates.
type Book struct{ m map[string]Alert }

// Apply records updates.
func (b *Book) Apply(us []Update) {
	if b.m == nil {
		b.m = map[string]Alert{}
	}
	for _, u := range us {
		b.m[u.Alert.ID] = u.Alert
	}
}

// Alerts returns the alerts ordered by start time then id.
func (b *Book) Alerts() []Alert {
	out := make([]Alert, 0, len(b.m))
	for _, a := range b.m {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Start.Equal(out[j].Start) {
			return out[i].Start.Before(out[j].Start)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Run processes a whole stream with a fresh engine and returns the final alerts.
func Run(cfg Config, events []Event) ([]Alert, Stats, error) {
	eng, err := New(cfg)
	if err != nil {
		return nil, Stats{}, err
	}
	var b Book
	for i := range events {
		us, err := eng.Process(events[i])
		if err != nil {
			return nil, eng.Stats(), fmt.Errorf("event %d: %w", i, err)
		}
		b.Apply(us)
	}
	return b.Alerts(), eng.Stats(), nil
}
