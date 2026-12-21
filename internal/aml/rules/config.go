package rules

import (
	"errors"
	"fmt"
	"time"
)

// Rule identifiers carried on every alert.
const (
	RuleStructuring = "structuring"
	RuleRapidInOut  = "rapid_in_out"
	RuleVelocity    = "velocity"
	RuleRing        = "round_amount_ring"
	RuleDormant     = "dormant_reactivation"
)

// RuleIDs lists every rule in evaluation order.
var RuleIDs = []string{RuleStructuring, RuleRapidInOut, RuleVelocity, RuleRing, RuleDormant}

const (
	day  = 24 * time.Hour
	aed  = int64(100) // minor units per dirham
	hour = time.Hour
)

// StructuringConfig configures the rule: many small inbound transfers kept just under a reporting
// threshold. Rationale: splitting a large sum into amounts below the
// threshold (smurfing) avoids a currency-transaction report; the tell is
// several inbound transfers, in a short span, each in [LowerPercent% of T, T).
type StructuringConfig struct {
	Enabled bool
	// Threshold is the reporting threshold T in minor units.
	Threshold int64
	// LowerPercent: an amount counts when LowerPercent/100*T <= amount < T.
	LowerPercent int
	// MinCount inbound transfers inside Window raise an alert.
	MinCount int
	Window   time.Duration
}

// RapidInOutConfig configures the rule: inbound funds leave quickly to a payee created recently.
// Rationale: a pass-through (funnel or mule) account holds money for minutes,
// not days, and pays it to a beneficiary added just before. Payroll is
// excluded because salary followed by a deposit to a new landlord has the same
// shape and is legitimate.
type RapidInOutConfig struct {
	Enabled bool
	// MinInbound is the least inbound sum (transfers) inside Window.
	MinInbound int64
	// Window M is how long after an inbound the outflow may follow.
	Window time.Duration
	// OutPercent: outflow to one new payee must be at least this % of the inbound.
	OutPercent int
	// NewPayeeAge D: the payee counts as new when created less than this before the outflow.
	NewPayeeAge time.Duration
	// IncludePayroll counts payroll (WPS) inflows too. Off by default; on only
	// to measure what the exclusion buys.
	IncludePayroll bool
}

// VelocityConfig configures the rule: activity far above the customer's own norm. Rationale: a
// compromised or mule account suddenly transacts many times a day; comparing
// to the customer's own trailing mean avoids flagging naturally busy
// businesses, and the floor stops a quiet customer's small jump alerting.
type VelocityConfig struct {
	Enabled bool
	// Window is the rolling window the count is taken over.
	Window time.Duration
	// Floor: fewer events than this in Window never alerts.
	Floor int
	// Multiple: events in Window must be at least Multiple x the daily baseline.
	Multiple float64
	// BaselineDays of trailing history (UTC days, excluding Window) form the baseline.
	BaselineDays int
	// MinHistoryDays of history are needed to use the customer's own baseline;
	// before that only Floor applies.
	MinHistoryDays int
	// MinBaseline is the least baseline, in events per day.
	MinBaseline float64
}

// RingConfig configures the rule: round amounts cycling among accounts back to the origin.
// Rationale: layering moves the same round sum around a closed set of
// accounts to create the look of trade; a cycle of equal round transfers
// among our own accounts inside a short span has no ordinary explanation.
type RingConfig struct {
	Enabled bool
	// MinAmount is the least amount of a hop; RoundUnit its granularity.
	MinAmount, RoundUnit int64
	// MinCycle..MaxCycle accounts in the cycle.
	MinCycle, MaxCycle int
	// Window: every hop of the cycle lies within this span.
	Window time.Duration
	// MaxEdges bounds the in-memory hop graph.
	MaxEdges int
}

// DormantConfig configures the rule: a long-quiet account wakes and moves money straight out.
// Rationale: dormant accounts are bought or taken over and used once.
type DormantConfig struct {
	Enabled bool
	// Quiet Q: no activity at all for at least this long before the first event.
	Quiet time.Duration
	// Window after reactivation in which in-and-out is looked for.
	Window time.Duration
	// MinInbound transfers in, and OutPercent of that out, inside Window.
	MinInbound int64
	OutPercent int
}

// Config holds every threshold. Zero is not a usable value: start from
// DefaultConfig.
type Config struct {
	Structuring StructuringConfig
	RapidInOut  RapidInOutConfig
	Velocity    VelocityConfig
	Ring        RingConfig
	Dormant     DormantConfig
	// MaxEvidence caps the event ids kept on one alert.
	MaxEvidence int
	// MaxWindowEvents caps the events held per customer per rule window.
	MaxWindowEvents int
	// Retention: a customer idle this long loses its window state (only its
	// last-activity time is kept, which the dormant rule needs).
	Retention time.Duration
	// SweepEvery is the stream-time interval between eviction passes.
	SweepEvery time.Duration
}

// DefaultConfig returns the tuned thresholds (see cmd/amleval for how).
// Amounts are minor units of AED.
func DefaultConfig() Config {
	return Config{
		Structuring: StructuringConfig{Enabled: true, Threshold: 10000 * aed, LowerPercent: 80, MinCount: 5, Window: 7 * day},
		RapidInOut:  RapidInOutConfig{Enabled: true, MinInbound: 15000 * aed, Window: 4 * hour, OutPercent: 88, NewPayeeAge: 2 * day},
		Velocity: VelocityConfig{Enabled: true, Window: day, Floor: 30, Multiple: 5, BaselineDays: 28,
			MinHistoryDays: 3, MinBaseline: 1},
		Ring:            RingConfig{Enabled: true, MinAmount: 1000 * aed, RoundUnit: 500 * aed, MinCycle: 3, MaxCycle: 6, Window: 2 * day, MaxEdges: 100000},
		Dormant:         DormantConfig{Enabled: true, Quiet: 45 * day, Window: 2 * day, MinInbound: 5000 * aed, OutPercent: 70},
		MaxEvidence:     50,
		MaxWindowEvents: 2048,
		Retention:       30 * day,
		SweepEvery:      hour,
	}
}

// Validate rejects thresholds that cannot work.
func (c Config) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.Structuring.Threshold <= 0 || c.Structuring.LowerPercent <= 0 || c.Structuring.LowerPercent >= 100 ||
		c.Structuring.MinCount < 2 || c.Structuring.Window <= 0 {
		bad("structuring: need threshold>0, 0<lower_percent<100, min_count>=2, window>0")
	}
	if c.RapidInOut.MinInbound <= 0 || c.RapidInOut.Window <= 0 || c.RapidInOut.OutPercent <= 0 ||
		c.RapidInOut.OutPercent > 100 || c.RapidInOut.NewPayeeAge <= 0 {
		bad("rapid_in_out: need min_inbound>0, window>0, 0<out_percent<=100, new_payee_age>0")
	}
	v := c.Velocity
	if v.Window <= 0 || v.Floor < 2 || v.Multiple < 1 || v.BaselineDays < 1 || v.MinHistoryDays < 1 ||
		v.MinHistoryDays > v.BaselineDays || v.MinBaseline <= 0 {
		bad("velocity: need window>0, floor>=2, multiple>=1, baseline_days>=min_history_days>=1, min_baseline>0")
	}
	if v.Floor > c.MaxWindowEvents {
		bad("velocity: floor exceeds max_window_events")
	}
	r := c.Ring
	if r.MinAmount <= 0 || r.RoundUnit <= 0 || r.MinCycle < 3 || r.MaxCycle < r.MinCycle || r.Window <= 0 || r.MaxEdges < 1 {
		bad("ring: need min_amount>0, round_unit>0, 3<=min_cycle<=max_cycle, window>0, max_edges>=1")
	}
	d := c.Dormant
	if d.Quiet <= 0 || d.Window <= 0 || d.MinInbound <= 0 || d.OutPercent <= 0 || d.OutPercent > 100 {
		bad("dormant: need quiet>0, window>0, min_inbound>0, 0<out_percent<=100")
	}
	if c.MaxEvidence < 1 || c.MaxWindowEvents < 2 || c.Retention <= 0 || c.SweepEvery <= 0 {
		bad("need max_evidence>=1, max_window_events>=2, retention>0, sweep_every>0")
	}
	if c.Retention < c.Structuring.Window || c.Retention < time.Duration(c.Velocity.BaselineDays)*day {
		bad("retention must cover the structuring window and the velocity baseline")
	}
	return errors.Join(errs...)
}

// mergeGap is how long after an alert's end a new hit of the same rule still
// belongs to the same pattern instance.
func (c Config) mergeGap(rule string) time.Duration {
	switch rule {
	case RuleStructuring:
		return c.Structuring.Window
	case RuleRapidInOut:
		return 2 * day // successive rounds through one funnel are one pattern
	case RuleVelocity:
		return c.Velocity.Window
	case RuleRing:
		return c.Ring.Window
	default:
		return c.Dormant.Window
	}
}
