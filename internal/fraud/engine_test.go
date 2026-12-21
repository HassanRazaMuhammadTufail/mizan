package fraud

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

const (
	custID   = "cust-7f3a9c"
	payeeID  = "payee-51be02"
	oldPayee = "payee-000001"
)

// base is a clean payment: an old customer paying an established payee a
// small amount from a known device at home. No rule fires on it.
func base() PaymentContext {
	return PaymentContext{
		PaymentID: "pay-1", CustomerID: custID, Kind: Outbound, Channel: ChannelApp,
		At: t0, AmountMinor: 200 * aed, Currency: "AED",
		CustomerSince: t0.Add(-400 * day), KYCTier: 2, SingleLimitMinor: 20000 * aed, BalanceMinor: 50000 * aed,
		Payee:   &Payee{ID: oldPayee, CreatedAt: t0.Add(-200 * day), AvailableAt: t0.Add(-200*day + time.Hour)},
		Session: &Session{DeviceFirstSeen: t0.Add(-300 * day), Country: "AE", PrevCountry: "AE", PrevSessionAt: t0.Add(-time.Hour)},
	}
}

func newPayee(created time.Duration) *Payee {
	return &Payee{ID: payeeID, CreatedAt: t0.Add(-created), AvailableAt: t0.Add(-created + time.Hour), FirstUse: true}
}

// only enables one rule.
func only(rule string) Config {
	c := DefaultConfig()
	c.NewPayeeCap.Enabled = rule == RuleNewPayeeCap
	c.NewPayeeAmount.Enabled = rule == RuleNewPayeeAmount
	c.CoolingOffFirst.Enabled = rule == RuleCoolingOffFirst
	c.Velocity.Enabled = rule == RuleVelocity
	c.NearLimit.Enabled = rule == RuleNearLimit
	c.NewDevice.Enabled = rule == RuleNewDevice
	c.GeoJump.Enabled = rule == RuleGeoJump
	c.DormantDrain.Enabled = rule == RuleDormantDrain
	return c
}

func decide(t *testing.T, cfg Config, h *MemoryHistory, p PaymentContext) Decision {
	t.Helper()
	if h == nil {
		h = NewMemoryHistory()
	}
	e, err := New(cfg, h)
	if err != nil {
		t.Fatal(err)
	}
	d, err := e.Decide(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func outPay(at time.Duration, amt int64, payee string, payeeCreated time.Duration) Activity {
	return Activity{At: t0.Add(-at), AmountMinor: amt, Outbound: true, PayeeID: payee, PayeeCreatedAt: t0.Add(-payeeCreated)}
}

type ruleCase struct {
	name string
	cfg  Config
	hist []Activity
	p    func(*PaymentContext)
	want []string // codes
	out  Outcome
}

func TestRuleBoundaries(t *testing.T) {
	cases := []ruleCase{
		{name: "clean", cfg: DefaultConfig(), p: func(*PaymentContext) {}, out: Allow},

		// new_payee_cap: total to payees younger than 24h > 10000 blocks; equal does not.
		{name: "cap at limit", cfg: only(RuleNewPayeeCap), hist: []Activity{outPay(time.Hour, 6000*aed, payeeID, 3*time.Hour)},
			p: func(p *PaymentContext) { p.Payee = newPayee(3 * time.Hour); p.AmountMinor = 4000 * aed }, out: Allow},
		{name: "cap over by one fils", cfg: only(RuleNewPayeeCap), hist: []Activity{outPay(time.Hour, 6000*aed, payeeID, 3*time.Hour)},
			p: func(p *PaymentContext) { p.Payee = newPayee(3 * time.Hour); p.AmountMinor = 4000*aed + 1 }, want: []string{CodeNewPayeeCap}, out: Block},
		{name: "cap sums other new payees", cfg: only(RuleNewPayeeCap), hist: []Activity{outPay(time.Hour, 9000*aed, "payee-other", 2*time.Hour)},
			p: func(p *PaymentContext) { p.Payee = newPayee(30 * time.Minute); p.AmountMinor = 1001 * aed }, want: []string{CodeNewPayeeCap}, out: Block},
		{name: "cap ignores payees 24h old", cfg: only(RuleNewPayeeCap), hist: []Activity{outPay(time.Hour, 9000*aed, "payee-other", day)},
			p: func(p *PaymentContext) { p.Payee = newPayee(30 * time.Minute); p.AmountMinor = 1001 * aed }, out: Allow},
		{name: "cap not for payee exactly 24h old", cfg: only(RuleNewPayeeCap),
			p: func(p *PaymentContext) { p.Payee = newPayee(day); p.AmountMinor = 15000 * aed }, out: Allow},
		{name: "cap for payee 24h less 1s", cfg: only(RuleNewPayeeCap),
			p: func(p *PaymentContext) { p.Payee = newPayee(day - time.Second); p.AmountMinor = 15000 * aed }, want: []string{CodeNewPayeeCap}, out: Block},

		// new_payee_amount: first use, payee < 7d, amount >= 3000.
		{name: "new payee amount at min", cfg: only(RuleNewPayeeAmount),
			p: func(p *PaymentContext) { p.Payee = newPayee(2 * day); p.AmountMinor = 3000 * aed }, want: []string{CodeNewPayeeAmount}, out: StepUp},
		{name: "new payee amount below min", cfg: only(RuleNewPayeeAmount),
			p: func(p *PaymentContext) { p.Payee = newPayee(2 * day); p.AmountMinor = 3000*aed - 1 }, out: Allow},
		{name: "new payee amount payee 7d old", cfg: only(RuleNewPayeeAmount),
			p: func(p *PaymentContext) { p.Payee = newPayee(7 * day); p.AmountMinor = 5000 * aed }, out: Allow},
		{name: "new payee amount not first use", cfg: only(RuleNewPayeeAmount),
			p: func(p *PaymentContext) {
				p.Payee = newPayee(2 * day)
				p.Payee.FirstUse = false
				p.AmountMinor = 5000 * aed
			}, out: Allow},
		{name: "internal transfer has no payee rules", cfg: DefaultConfig(),
			p: func(p *PaymentContext) { p.Kind = Internal; p.Payee = nil; p.AmountMinor = 9000 * aed }, out: Allow},

		// cooling_off_first_use: within [available, available+15m), amount >= 1000.
		{name: "cooling-off at end", cfg: only(RuleCoolingOffFirst),
			p: func(p *PaymentContext) { p.Payee = newPayee(time.Hour); p.AmountMinor = 1000 * aed }, want: []string{CodeCoolingOffFirst}, out: StepUp},
		{name: "cooling-off 15m after", cfg: only(RuleCoolingOffFirst),
			p: func(p *PaymentContext) { p.Payee = newPayee(time.Hour + 15*time.Minute); p.AmountMinor = 1000 * aed }, out: Allow},
		{name: "cooling-off 15m less 1s after", cfg: only(RuleCoolingOffFirst),
			p: func(p *PaymentContext) {
				p.Payee = newPayee(time.Hour + 15*time.Minute - time.Second)
				p.AmountMinor = 1000 * aed
			},
			want: []string{CodeCoolingOffFirst}, out: StepUp},
		{name: "cooling-off small amount", cfg: only(RuleCoolingOffFirst),
			p: func(p *PaymentContext) { p.Payee = newPayee(time.Hour); p.AmountMinor = 1000*aed - 1 }, out: Allow},
		{name: "cooling-off not ended", cfg: only(RuleCoolingOffFirst),
			p: func(p *PaymentContext) { p.Payee = newPayee(59 * time.Minute); p.AmountMinor = 5000 * aed }, out: Allow},

		// velocity: count in 1h incl. this: 5 step-up, 8 review; exactly 1h old does not count.
		{name: "velocity 4", cfg: only(RuleVelocity), hist: burst(3, 10*time.Minute), p: func(*PaymentContext) {}, out: Allow},
		{name: "velocity 5", cfg: only(RuleVelocity), hist: burst(4, 10*time.Minute), p: func(*PaymentContext) {},
			want: []string{CodeVelocityStepUp}, out: StepUp},
		{name: "velocity 7", cfg: only(RuleVelocity), hist: burst(6, 5*time.Minute), p: func(*PaymentContext) {},
			want: []string{CodeVelocityStepUp}, out: StepUp},
		{name: "velocity 8", cfg: only(RuleVelocity), hist: burst(7, 5*time.Minute), p: func(*PaymentContext) {},
			want: []string{CodeVelocityReview}, out: Review},
		{name: "velocity window edge", cfg: only(RuleVelocity), hist: append(burst(3, 10*time.Minute), outPay(time.Hour, aed, oldPayee, 300*day)),
			p: func(*PaymentContext) {}, out: Allow},
		{name: "velocity 5 under total", cfg: only(RuleVelocity), hist: burstOf(4, 10*time.Minute, 100*aed), p: func(p *PaymentContext) { p.AmountMinor = 2600*aed - 1 },
			out: Allow},
		{name: "velocity 5 at total", cfg: only(RuleVelocity), hist: burstOf(4, 10*time.Minute, 100*aed), p: func(p *PaymentContext) { p.AmountMinor = 2600 * aed },
			want: []string{CodeVelocityStepUp}, out: StepUp},
		{name: "velocity 8 small amounts", cfg: only(RuleVelocity), hist: burstOf(7, 5*time.Minute, aed), p: func(p *PaymentContext) { p.AmountMinor = aed },
			want: []string{CodeVelocityReview}, out: Review},
		{name: "velocity ignores money in", cfg: only(RuleVelocity), hist: inbound(6, 5*time.Minute), p: func(*PaymentContext) {}, out: Allow},

		// near_limit_repeat: >= 90% of the single limit (20000 -> 18000), 3 in 24h.
		{name: "near limit 3", cfg: only(RuleNearLimit), hist: []Activity{outPay(time.Hour, 18000*aed, oldPayee, 300*day), outPay(20*time.Hour, 19999*aed, oldPayee, 300*day)},
			p: func(p *PaymentContext) { p.AmountMinor = 18000 * aed }, want: []string{CodeNearLimit}, out: Review},
		{name: "near limit one below percent", cfg: only(RuleNearLimit), hist: []Activity{outPay(time.Hour, 18000*aed-1, oldPayee, 300*day), outPay(20*time.Hour, 19999*aed, oldPayee, 300*day)},
			p: func(p *PaymentContext) { p.AmountMinor = 18000 * aed }, out: Allow},
		{name: "near limit outside 24h", cfg: only(RuleNearLimit), hist: []Activity{outPay(time.Hour, 18000*aed, oldPayee, 300*day), outPay(day, 19999*aed, oldPayee, 300*day)},
			p: func(p *PaymentContext) { p.AmountMinor = 18000 * aed }, out: Allow},
		{name: "near limit this one small", cfg: only(RuleNearLimit), hist: []Activity{outPay(time.Hour, 18000*aed, oldPayee, 300*day), outPay(2*time.Hour, 19999*aed, oldPayee, 300*day)},
			p: func(p *PaymentContext) { p.AmountMinor = 17999 * aed }, out: Allow},
		{name: "near limit unknown limit", cfg: only(RuleNearLimit), hist: []Activity{outPay(time.Hour, 18000*aed, oldPayee, 300*day), outPay(2*time.Hour, 19999*aed, oldPayee, 300*day)},
			p: func(p *PaymentContext) { p.AmountMinor = 18000 * aed; p.SingleLimitMinor = 0 }, out: Allow},

		// new_device: first seen < 24h, amount >= 1000.
		{name: "new device", cfg: only(RuleNewDevice), p: func(p *PaymentContext) {
			p.Session.DeviceFirstSeen = t0.Add(-day + time.Second)
			p.AmountMinor = 1000 * aed
		}, want: []string{CodeNewDevice}, out: StepUp},
		{name: "device 24h old", cfg: only(RuleNewDevice), p: func(p *PaymentContext) { p.Session.DeviceFirstSeen = t0.Add(-day); p.AmountMinor = 1000 * aed }, out: Allow},
		{name: "new device small", cfg: only(RuleNewDevice), p: func(p *PaymentContext) { p.Session.DeviceFirstSeen = t0; p.AmountMinor = 1000*aed - 1 }, out: Allow},
		{name: "no session", cfg: DefaultConfig(), p: func(p *PaymentContext) { p.Session = nil; p.AmountMinor = 9000 * aed }, out: Allow},

		// geo_jump: country differs from a session < 2h ago, amount >= 500.
		{name: "geo jump", cfg: only(RuleGeoJump), p: func(p *PaymentContext) {
			p.Session.Country = "NG"
			p.Session.PrevSessionAt = t0.Add(-2*time.Hour + time.Second)
			p.AmountMinor = 500 * aed
		}, want: []string{CodeGeoJump}, out: Review},
		{name: "geo jump 2h", cfg: only(RuleGeoJump), p: func(p *PaymentContext) {
			p.Session.Country = "NG"
			p.Session.PrevSessionAt = t0.Add(-2 * time.Hour)
			p.AmountMinor = 500 * aed
		}, out: Allow},
		{name: "geo unknown country", cfg: only(RuleGeoJump), p: func(p *PaymentContext) { p.Session.Country = ""; p.AmountMinor = 5000 * aed }, out: Allow},
		{name: "geo small", cfg: only(RuleGeoJump), p: func(p *PaymentContext) { p.Session.Country = "NG"; p.AmountMinor = 500*aed - 1 }, out: Allow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewMemoryHistory()
			for _, a := range tc.hist {
				h.Add(custID, a)
			}
			p := base()
			tc.p(&p)
			d := decide(t, tc.cfg, h, p)
			if d.Outcome != tc.out || !reflect.DeepEqual(d.Codes(), nonNil(tc.want)) {
				t.Fatalf("got %s %v, want %s %v (%+v)", d.Outcome, d.Codes(), tc.out, tc.want, d.Reasons)
			}
		})
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// burst is n earlier payments of AED 700, step apart: with the base payment
// of AED 200, four of them total exactly the velocity step-up total.
func burst(n int, step time.Duration) []Activity { return burstOf(n, step, 700*aed) }

func burstOf(n int, step time.Duration, amt int64) []Activity {
	var a []Activity
	for i := 1; i <= n; i++ {
		a = append(a, outPay(time.Duration(i)*step, amt, oldPayee, 300*day))
	}
	return a
}

func inbound(n int, step time.Duration) []Activity {
	var a []Activity
	for i := 1; i <= n; i++ {
		a = append(a, Activity{At: t0.Add(-time.Duration(i) * step), AmountMinor: 100 * aed})
	}
	return a
}

func TestDormantDrain(t *testing.T) {
	cfg := only(RuleDormantDrain)
	drain := func(p *PaymentContext) { p.AmountMinor = 7000 * aed; p.BalanceMinor = 10000 * aed }
	cases := []struct {
		name string
		hist []Activity
		p    func(*PaymentContext)
		out  Outcome
	}{
		// woke = t0-7d; quiet from t0-97d. Last activity at or before t0-97d is dormant.
		{"idle exactly 90d before window", []Activity{{At: t0.Add(-97 * day), AmountMinor: aed}}, drain, Review},
		{"idle 90d less 1s", []Activity{{At: t0.Add(-97*day + time.Second), AmountMinor: aed}}, drain, Allow},
		{"woke with an inbound inside the window", []Activity{{At: t0.Add(-200 * day)}, {At: t0.Add(-day), AmountMinor: 9000 * aed}}, drain, Review},
		{"never active", nil, drain, Review},
		{"below 70%", []Activity{{At: t0.Add(-200 * day)}}, func(p *PaymentContext) { p.AmountMinor = 7000*aed - 1; p.BalanceMinor = 10000 * aed }, Allow},
		{"below min amount", []Activity{{At: t0.Add(-200 * day)}}, func(p *PaymentContext) { p.AmountMinor = 2000*aed - 1; p.BalanceMinor = 2000 * aed }, Allow},
		{"customer too new to be dormant", nil, func(p *PaymentContext) { drain(p); p.CustomerSince = t0.Add(-96 * day) }, Allow},
		{"unknown balance", nil, func(p *PaymentContext) { drain(p); p.BalanceMinor = 0 }, Allow},
		{"active account", []Activity{{At: t0.Add(-10 * day)}}, drain, Allow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewMemoryHistory()
			for _, a := range tc.hist {
				h.Add(custID, a)
			}
			p := base()
			tc.p(&p)
			if d := decide(t, cfg, h, p); d.Outcome != tc.out {
				t.Fatalf("got %s %+v, want %s", d.Outcome, d.Reasons, tc.out)
			}
		})
	}
}

func TestCombinePrecedence(t *testing.T) {
	su := func(rule string) Reason { return Reason{Rule: rule, Outcome: StepUp} }
	rv := Reason{Rule: RuleGeoJump, Outcome: Review}
	bl := Reason{Rule: RuleNewPayeeCap, Outcome: Block}
	cases := []struct {
		name      string
		in        []Reason
		passed    bool
		escalate  int
		out       Outcome
		escalated bool
	}{
		{"none", nil, false, 2, Allow, false},
		{"one step-up", []Reason{su("a")}, false, 2, StepUp, false},
		{"one step-up passed", []Reason{su("a")}, true, 2, Allow, false},
		{"two step-ups escalate", []Reason{su("a"), su("b")}, false, 2, Review, true},
		{"two step-ups passed still review", []Reason{su("a"), su("b")}, true, 2, Review, true},
		{"escalation off", []Reason{su("a"), su("b"), su("c")}, false, 0, StepUp, false},
		{"review beats step-up", []Reason{su("a"), rv}, false, 0, Review, false},
		{"step-up passed does not clear review", []Reason{su("a"), rv}, true, 0, Review, false},
		{"block beats all", []Reason{su("a"), su("b"), rv, bl}, true, 2, Block, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := combine(append([]Reason(nil), tc.in...), tc.passed, tc.escalate, "v")
			if d.Outcome != tc.out || d.Escalated != tc.escalated {
				t.Fatalf("got %s escalated=%v, want %s escalated=%v", d.Outcome, d.Escalated, tc.out, tc.escalated)
			}
			for _, r := range d.Reasons {
				if r.Satisfied != (tc.passed && r.Outcome == StepUp) {
					t.Fatalf("satisfied wrong on %+v", r)
				}
			}
		})
	}
}

// takeover fires several rules at once; it is used for order, determinism and PII checks.
func takeover() (*MemoryHistory, PaymentContext) {
	h := NewMemoryHistory()
	for _, a := range burst(5, 4*time.Minute) {
		h.Add(custID, a)
	}
	p := base()
	p.Payee = newPayee(time.Hour + time.Minute)
	p.AmountMinor = 12000 * aed
	p.Session = &Session{DeviceFirstSeen: t0.Add(-10 * time.Minute), Country: "KP", PrevCountry: "AE", PrevSessionAt: t0.Add(-30 * time.Minute)}
	return h, p
}

func TestReasonOrderAndDeterminism(t *testing.T) {
	h, p := takeover()
	want := []string{CodeNewPayeeCap, CodeNewPayeeAmount, CodeCoolingOffFirst, CodeVelocityStepUp, CodeNewDevice, CodeGeoJump}
	first := decide(t, DefaultConfig(), h, p)
	if first.Outcome != Block || !reflect.DeepEqual(first.Codes(), want) {
		t.Fatalf("got %s %v", first.Outcome, first.Codes())
	}
	b1, _ := json.Marshal(first)
	for i := 0; i < 50; i++ {
		d := decide(t, DefaultConfig(), h, p)
		b2, _ := json.Marshal(d)
		if string(b1) != string(b2) {
			t.Fatalf("run %d differs:\n%s\n%s", i, b1, b2)
		}
	}
	// History order does not matter.
	h2 := NewMemoryHistory()
	acts, _ := h.Since(context.Background(), custID, t0.Add(-day), t0)
	for i := len(acts) - 1; i >= 0; i-- {
		h2.Add(custID, acts[i])
	}
	if b2, _ := json.Marshal(decide(t, DefaultConfig(), h2, p)); string(b1) != string(b2) {
		t.Fatal("decision depends on history insertion order")
	}
}

func TestNoPersonalDataInDecision(t *testing.T) {
	h, p := takeover()
	d := decide(t, DefaultConfig(), h, p)
	b, _ := json.Marshal(d)
	for _, s := range []string{custID, payeeID, oldPayee, p.PaymentID, "KP", "AE"} {
		if strings.Contains(string(b), s) {
			t.Fatalf("decision contains %q: %s", s, b)
		}
	}
}

type failingHistory struct{ err error }

func (f failingHistory) Since(context.Context, string, time.Time, time.Time) ([]Activity, error) {
	return nil, f.err
}

func (f failingHistory) LastBefore(context.Context, string, time.Time) (time.Time, bool, error) {
	return time.Time{}, false, f.err
}

func TestErrorsAreNotDecisions(t *testing.T) {
	boom := errors.New("db down")
	e, err := New(DefaultConfig(), failingHistory{boom})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Decide(context.Background(), base()); !errors.Is(err, boom) {
		t.Fatalf("want history error, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.Decide(ctx, base()); !errors.Is(err, context.Canceled) {
		t.Fatalf("want canceled, got %v", err)
	}
	for name, mut := range map[string]func(*PaymentContext){
		"no customer":         func(p *PaymentContext) { p.CustomerID = "" },
		"no time":             func(p *PaymentContext) { p.At = time.Time{} },
		"zero amount":         func(p *PaymentContext) { p.AmountMinor = 0 },
		"bad kind":            func(p *PaymentContext) { p.Kind = 0 },
		"outbound no payee":   func(p *PaymentContext) { p.Payee = nil },
		"internal with payee": func(p *PaymentContext) { p.Kind = Internal },
	} {
		p := base()
		mut(&p)
		if _, err := e.Decide(context.Background(), p); !errors.Is(err, ErrInvalidContext) {
			t.Errorf("%s: want ErrInvalidContext, got %v", name, err)
		}
	}
	cfg := DefaultConfig()
	cfg.MaxHistory = cfg.Velocity.ReviewCount
	h := NewMemoryHistory()
	for _, a := range burst(cfg.MaxHistory+1, time.Minute) {
		h.Add(custID, a)
	}
	e2, _ := New(cfg, h)
	if _, err := e2.Decide(context.Background(), base()); !errors.Is(err, ErrHistoryTooLarge) {
		t.Fatalf("want ErrHistoryTooLarge, got %v", err)
	}
}

func TestConfigValidate(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Config){
		"cap":          func(c *Config) { c.NewPayeeCap.Cap = 0 },
		"cap age":      func(c *Config) { c.NewPayeeCap.Age = 0 },
		"amount":       func(c *Config) { c.NewPayeeAmount.MinAmount = -1 },
		"cooling":      func(c *Config) { c.CoolingOffFirst.Within = 0 },
		"velocity":     func(c *Config) { c.Velocity.ReviewCount = c.Velocity.StepUpCount },
		"velocity min": func(c *Config) { c.Velocity.StepUpCount = 1 },
		"velocity tot": func(c *Config) { c.Velocity.StepUpTotal = -1 },
		"near pct":     func(c *Config) { c.NearLimit.Percent = 101 },
		"near count":   func(c *Config) { c.NearLimit.Count = 1 },
		"device":       func(c *Config) { c.NewDevice.Age = 0 },
		"geo":          func(c *Config) { c.GeoJump.MinAmount = 0 },
		"dormant":      func(c *Config) { c.DormantDrain.Window = c.DormantDrain.Quiet },
		"dormant pct":  func(c *Config) { c.DormantDrain.Percent = 0 },
		"escalate 1":   func(c *Config) { c.EscalateStepUps = 1 },
		"history":      func(c *Config) { c.MaxHistory = 1 },
	} {
		c := DefaultConfig()
		mut(&c)
		if c.Validate() == nil {
			t.Errorf("%s: want error", name)
		}
		if _, err := New(c, NewMemoryHistory()); err == nil {
			t.Errorf("%s: New accepted invalid config", name)
		}
	}
	a, b := DefaultConfig(), DefaultConfig()
	b.Velocity.StepUpCount++
	if a.Version() == b.Version() || a.Version() != DefaultConfig().Version() {
		t.Fatal("config version must be stable and change with thresholds")
	}
}

func TestMockStepUp(t *testing.T) {
	ctx := context.Background()
	m := MockStepUp{Key: []byte("test-key"), Code: "123456"}
	c, err := m.Challenge(ctx, custID, "pay-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pay, ch, resp string
		ok            bool
	}{
		{"pay-1", c, "123456", true},
		{"pay-1", c, "123457", false},
		{"pay-2", c, "123456", false},
		{"pay-1", "x", "123456", false},
	} {
		if ok, err := m.Verify(ctx, custID, tc.pay, tc.ch, tc.resp); err != nil || ok != tc.ok {
			t.Errorf("%+v: got %v %v", tc, ok, err)
		}
	}
	if _, err := (MockStepUp{}).Challenge(ctx, custID, "p"); !errors.Is(err, ErrStepUp) {
		t.Fatal("unconfigured mock must refuse")
	}
}
