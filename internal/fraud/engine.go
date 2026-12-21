package fraud

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrInvalidContext reports a PaymentContext the rules cannot judge.
var ErrInvalidContext = errors.New("fraud: invalid payment context")

// ErrHistoryTooLarge reports more activity in the look-back than MaxHistory.
var ErrHistoryTooLarge = errors.New("fraud: history exceeds max_history")

// Engine evaluates the rules. It holds no mutable state and is safe for
// concurrent use.
type Engine struct {
	cfg     Config
	hist    History
	version string
}

var _ Decider = (*Engine)(nil)

// New validates cfg and returns an engine reading history from h.
func New(cfg Config, h History) (*Engine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if h == nil {
		return nil, errors.New("fraud: nil history")
	}
	return &Engine{cfg: cfg, hist: h, version: cfg.Version()}, nil
}

// Config returns the thresholds in use.
func (e *Engine) Config() Config { return e.cfg }

func validate(p *PaymentContext) error {
	switch {
	case p.CustomerID == "":
		return fmt.Errorf("%w: customer id", ErrInvalidContext)
	case p.At.IsZero():
		return fmt.Errorf("%w: at", ErrInvalidContext)
	case p.AmountMinor <= 0:
		return fmt.Errorf("%w: amount", ErrInvalidContext)
	case p.Kind != Outbound && p.Kind != Internal:
		return fmt.Errorf("%w: kind", ErrInvalidContext)
	case p.Kind == Outbound && (p.Payee == nil || p.Payee.ID == "" || p.Payee.CreatedAt.IsZero()):
		return fmt.Errorf("%w: outbound payment needs its payee", ErrInvalidContext)
	case p.Kind == Internal && p.Payee != nil:
		return fmt.Errorf("%w: internal transfer has no payee", ErrInvalidContext)
	}
	return nil
}

// Decide evaluates every enabled rule and combines them (see combine). An
// error means no decision: the caller must not treat it as Allow.
func (e *Engine) Decide(ctx context.Context, p PaymentContext) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	if err := validate(&p); err != nil {
		return Decision{}, err
	}
	hist, err := e.hist.Since(ctx, p.CustomerID, p.At.Add(-e.cfg.lookback()), p.At)
	if err != nil {
		return Decision{}, fmt.Errorf("fraud: history: %w", err)
	}
	if len(hist) > e.cfg.MaxHistory {
		return Decision{}, ErrHistoryTooLarge
	}
	reasons := make([]Reason, 0, 2)
	add := func(r Reason, ok bool) {
		if ok {
			reasons = append(reasons, r)
		}
	}
	c := &e.cfg
	add(c.newPayeeCap(&p, hist))
	add(c.newPayeeAmount(&p))
	add(c.coolingOffFirst(&p))
	add(c.velocity(&p, hist))
	add(c.nearLimit(&p, hist))
	add(c.newDevice(&p))
	add(c.geoJump(&p))
	r, ok, err := c.dormantDrain(ctx, e.hist, &p)
	if err != nil {
		return Decision{}, fmt.Errorf("fraud: history: %w", err)
	}
	add(r, ok)
	return combine(reasons, p.StepUpPassed, c.EscalateStepUps, e.version), nil
}

// combine applies the precedence Block > Review > StepUp > Allow:
//  1. each reason carries the outcome its rule asks for;
//  2. EscalateStepUps or more StepUp reasons raise the decision to Review
//     (escalation counts before step-up, so passing step-up does not clear it);
//  3. a passed step-up satisfies the StepUp reasons;
//  4. the decision is the highest remaining outcome, Allow if none.
func combine(reasons []Reason, stepUpPassed bool, escalateAt int, version string) Decision {
	d := Decision{Outcome: Allow, Reasons: reasons, ConfigVersion: version}
	stepUps := 0
	for i := range reasons {
		r := &reasons[i]
		if r.Outcome == StepUp {
			stepUps++
			if stepUpPassed {
				r.Satisfied = true
				continue
			}
		}
		if r.Outcome > d.Outcome {
			d.Outcome = r.Outcome
		}
	}
	if escalateAt > 0 && stepUps >= escalateAt && d.Outcome < Review {
		d.Outcome, d.Escalated = Review, true
	}
	return d
}

func age(at, since time.Time) time.Duration { return at.Sub(since) }

// within reports 0 <= at - t < w.
func within(at, t time.Time, w time.Duration) bool {
	d := at.Sub(t)
	return d >= 0 && d < w
}

func (c *Config) newPayeeCap(p *PaymentContext, hist []Activity) (Reason, bool) {
	r := c.NewPayeeCap
	if !r.Enabled || p.Payee == nil || age(p.At, p.Payee.CreatedAt) >= r.Age {
		return Reason{}, false
	}
	sum := p.AmountMinor
	for i := range hist {
		a := &hist[i]
		if a.Outbound && a.PayeeID != "" && within(p.At, a.PayeeCreatedAt, r.Age) && !a.At.After(p.At) {
			sum += a.AmountMinor
		}
	}
	if sum <= r.Cap {
		return Reason{}, false
	}
	return Reason{Rule: RuleNewPayeeCap, Code: CodeNewPayeeCap, Outcome: Block,
		Detail: fmt.Sprintf("new_payee_total=%d cap=%d age=%s", sum, r.Cap, r.Age)}, true
}

func (c *Config) newPayeeAmount(p *PaymentContext) (Reason, bool) {
	r := c.NewPayeeAmount
	if !r.Enabled || p.Payee == nil || !p.Payee.FirstUse || age(p.At, p.Payee.CreatedAt) >= r.Age || p.AmountMinor < r.MinAmount {
		return Reason{}, false
	}
	return Reason{Rule: RuleNewPayeeAmount, Code: CodeNewPayeeAmount, Outcome: StepUp,
		Detail: fmt.Sprintf("amount=%d min=%d payee_age=%s", p.AmountMinor, r.MinAmount, age(p.At, p.Payee.CreatedAt))}, true
}

func (c *Config) coolingOffFirst(p *PaymentContext) (Reason, bool) {
	r := c.CoolingOffFirst
	if !r.Enabled || p.Payee == nil || !p.Payee.FirstUse || p.Payee.AvailableAt.IsZero() ||
		!within(p.At, p.Payee.AvailableAt, r.Within) || p.AmountMinor < r.MinAmount {
		return Reason{}, false
	}
	return Reason{Rule: RuleCoolingOffFirst, Code: CodeCoolingOffFirst, Outcome: StepUp,
		Detail: fmt.Sprintf("after_cooling_off=%s within=%s amount=%d", age(p.At, p.Payee.AvailableAt), r.Within, p.AmountMinor)}, true
}

func (c *Config) velocity(p *PaymentContext, hist []Activity) (Reason, bool) {
	r := c.Velocity
	if !r.Enabled {
		return Reason{}, false
	}
	n, total := 1, p.AmountMinor
	for i := range hist {
		if hist[i].Outbound && within(p.At, hist[i].At, r.Window) {
			n++
			total += hist[i].AmountMinor
		}
	}
	switch {
	case n >= r.ReviewCount:
		return Reason{Rule: RuleVelocity, Code: CodeVelocityReview, Outcome: Review,
			Detail: fmt.Sprintf("count=%d review_at=%d window=%s", n, r.ReviewCount, r.Window)}, true
	case n >= r.StepUpCount && total >= r.StepUpTotal:
		return Reason{Rule: RuleVelocity, Code: CodeVelocityStepUp, Outcome: StepUp,
			Detail: fmt.Sprintf("count=%d total=%d step_up_at=%d/%d window=%s", n, total, r.StepUpCount, r.StepUpTotal, r.Window)}, true
	}
	return Reason{}, false
}

// nearLimit counts amounts with amount*100 >= Percent*limit.
func (c *Config) nearLimit(p *PaymentContext, hist []Activity) (Reason, bool) {
	r := c.NearLimit
	lim := p.SingleLimitMinor
	if !r.Enabled || lim <= 0 {
		return Reason{}, false
	}
	near := func(amt int64) bool { return mulGE(amt, 100, int64(r.Percent), lim) }
	if !near(p.AmountMinor) {
		return Reason{}, false
	}
	n := 1
	for i := range hist {
		if hist[i].Outbound && within(p.At, hist[i].At, r.Window) && near(hist[i].AmountMinor) {
			n++
		}
	}
	if n < r.Count {
		return Reason{}, false
	}
	return Reason{Rule: RuleNearLimit, Code: CodeNearLimit, Outcome: Review,
		Detail: fmt.Sprintf("count=%d min_count=%d percent=%d window=%s", n, r.Count, r.Percent, r.Window)}, true
}

// mulGE reports a*b >= c*d for non-negative values without overflow for
// amounts below 9e16 minor units (a, c are amounts, b, d at most 100).
func mulGE(a, b, c, d int64) bool { return a*b >= c*d }

func (c *Config) newDevice(p *PaymentContext) (Reason, bool) {
	r := c.NewDevice
	s := p.Session
	if !r.Enabled || s == nil || s.DeviceFirstSeen.IsZero() || !within(p.At, s.DeviceFirstSeen, r.Age) || p.AmountMinor < r.MinAmount {
		return Reason{}, false
	}
	return Reason{Rule: RuleNewDevice, Code: CodeNewDevice, Outcome: StepUp,
		Detail: fmt.Sprintf("device_age=%s age=%s amount=%d", age(p.At, s.DeviceFirstSeen), r.Age, p.AmountMinor)}, true
}

func (c *Config) geoJump(p *PaymentContext) (Reason, bool) {
	r := c.GeoJump
	s := p.Session
	if !r.Enabled || s == nil || s.Country == "" || s.PrevCountry == "" || s.Country == s.PrevCountry ||
		s.PrevSessionAt.IsZero() || !within(p.At, s.PrevSessionAt, r.Within) || p.AmountMinor < r.MinAmount {
		return Reason{}, false
	}
	// The countries are compared, never written: the detail says only that they differ.
	return Reason{Rule: RuleGeoJump, Code: CodeGeoJump, Outcome: Review,
		Detail: fmt.Sprintf("country_changed=true since_prev=%s within=%s amount=%d", age(p.At, s.PrevSessionAt), r.Within, p.AmountMinor)}, true
}

func (c *Config) dormantDrain(ctx context.Context, h History, p *PaymentContext) (Reason, bool, error) {
	r := c.DormantDrain
	if !r.Enabled || p.BalanceMinor <= 0 || p.AmountMinor < r.MinAmount || !mulGE(p.AmountMinor, 100, int64(r.Percent), p.BalanceMinor) {
		return Reason{}, false, nil
	}
	woke := p.At.Add(-r.Window)     // the account woke at or after this
	quietFrom := woke.Add(-r.Quiet) // and was silent since this
	if p.CustomerSince.IsZero() || p.CustomerSince.After(quietFrom) {
		return Reason{}, false, nil // too new to have been dormant
	}
	last, ok, err := h.LastBefore(ctx, p.CustomerID, woke)
	if err != nil {
		return Reason{}, false, err
	}
	if ok && last.After(quietFrom) {
		return Reason{}, false, nil
	}
	quiet := "never_active"
	if ok {
		quiet = fmt.Sprintf("idle_before_window=%s", woke.Sub(last).Truncate(time.Hour))
	}
	return Reason{Rule: RuleDormantDrain, Code: CodeDormantDrain, Outcome: Review,
		Detail: fmt.Sprintf("%s min_quiet=%s percent_of_balance>=%d amount=%d", quiet, r.Quiet, r.Percent, p.AmountMinor)}, true, nil
}
