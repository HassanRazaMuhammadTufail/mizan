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
// DefaultConfig, or read a settings file over it with LoadConfig.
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

// Limits on what a settings file may ask for.
const (
	// maxAmount (AED 10 trillion) keeps the rules' percentage sums inside int64.
	maxAmount = 1_000_000_000_000_000
	// maxEvidence stays well under the 10,000 ids aml.alerts accepts.
	maxEvidence = 1000
	// maxCycle stays well under the 1,000 customers aml.alerts accepts.
	maxCycle = 100
)

// Validate rejects thresholds that cannot work. Each problem names its
// setting as the settings file does (LoadConfig).
func (c Config) Validate() error {
	var errs []error
	need := func(ok bool, name, want string) {
		if !ok {
			errs = append(errs, fmt.Errorf("%s: want %s", name, want))
		}
	}
	amount := func(v int64, name string) {
		need(v > 0 && v <= maxAmount, name, fmt.Sprintf("1 to %d fils", int64(maxAmount)))
	}
	percent := func(v int, name string) { need(v > 0 && v <= 100, name, "1 to 100") }
	// A window the engine does not keep a customer's events for would
	// silently be shorter than the setting says.
	window := func(v time.Duration, name string) {
		need(v > 0 && v <= c.Retention, name, "more than 0 and at most retention ("+format(&c.Retention)+")")
	}

	s := c.Structuring
	amount(s.Threshold, "structuring.threshold_minor")
	need(s.LowerPercent > 0 && s.LowerPercent < 100, "structuring.lower_percent", "1 to 99")
	need(s.MinCount >= 2 && s.MinCount <= c.MaxWindowEvents, "structuring.min_count", "2 to max_window_events")
	window(s.Window, "structuring.window")

	r := c.RapidInOut
	amount(r.MinInbound, "rapid_in_out.min_inbound_minor")
	window(r.Window, "rapid_in_out.window")
	percent(r.OutPercent, "rapid_in_out.out_percent")
	need(r.NewPayeeAge > 0, "rapid_in_out.new_payee_age", "more than 0")

	v := c.Velocity
	window(v.Window, "velocity.window")
	need(v.Floor >= 2 && v.Floor <= c.MaxWindowEvents, "velocity.floor", "2 to max_window_events")
	need(v.Multiple >= 1, "velocity.multiple", "at least 1")
	need(v.BaselineDays >= 1 && int64(v.BaselineDays) <= int64(c.Retention/day), "velocity.baseline_days",
		"at least 1 and at most retention ("+format(&c.Retention)+")")
	need(v.MinHistoryDays >= 1 && v.MinHistoryDays <= v.BaselineDays, "velocity.min_history_days", "1 to baseline_days")
	need(v.MinBaseline > 0, "velocity.min_baseline", "more than 0")

	g := c.Ring
	amount(g.MinAmount, "round_amount_ring.min_amount_minor")
	amount(g.RoundUnit, "round_amount_ring.round_unit_minor")
	need(g.MinCycle >= 3, "round_amount_ring.min_cycle", "at least 3")
	need(g.MaxCycle >= g.MinCycle && g.MaxCycle <= maxCycle, "round_amount_ring.max_cycle", fmt.Sprintf("min_cycle to %d", maxCycle))
	need(g.Window > 0, "round_amount_ring.window", "more than 0")
	need(g.MaxEdges >= 1, "round_amount_ring.max_edges", "at least 1")

	d := c.Dormant
	need(d.Quiet > 0, "dormant_reactivation.quiet", "more than 0")
	window(d.Window, "dormant_reactivation.window")
	amount(d.MinInbound, "dormant_reactivation.min_inbound_minor")
	percent(d.OutPercent, "dormant_reactivation.out_percent")

	need(c.MaxEvidence >= 1 && c.MaxEvidence <= maxEvidence, "max_evidence", fmt.Sprintf("1 to %d", maxEvidence))
	need(c.MaxWindowEvents >= 2, "max_window_events", "at least 2")
	need(c.Retention > 0, "retention", "more than 0")
	need(c.SweepEvery > 0, "sweep_every", "more than 0")
	return errors.Join(errs...)
}

// mergeGap is how long after an alert's end a new hit of the same rule still
// belongs to the same pattern instance.
func (c Config) mergeGap(rule string) time.Duration {
	switch rule {
	case RuleStructuring:
		return c.Structuring.Window
	case RuleRapidInOut:
		// Successive rounds through one funnel are one pattern. Never less
		// than the window: hits that share events must share an alert.
		return max(2*day, c.RapidInOut.Window)
	case RuleVelocity:
		return c.Velocity.Window
	case RuleRing:
		return c.Ring.Window
	default:
		return c.Dormant.Window
	}
}
