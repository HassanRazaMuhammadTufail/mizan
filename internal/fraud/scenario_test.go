package fraud

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"testing"
	"time"
)

// The synthetic evaluation. A generator plants five fraud typologies among
// ordinary customers (who include the awkward legitimate cases: rent to a new
// landlord, bill-day bursts, VPN country flips, new phones, near-limit business
// payments, a dormant customer returning and moving their money out) and
// "careful" fraud variants built to slip under the thresholds.
//
// DefaultConfig was fixed from the rule rationale before this generator
// existed. One change was made after a run: velocity's StepUpTotal, after the
// tuning seed showed velocity firing on 69% of legitimate step-ups (bill-day
// bursts of small payments). That run also
// printed the held-out numbers (the test prints both sets), so the held-out set
// was seen once before the change; the design doc gives the numbers before and
// after. No other threshold was changed. These numbers measure the rules
// against a generator written by the same author, so they are an upper bound
// on real performance, not an estimate of it.

const (
	simDays      = 60
	tuningSeed   = 101
	fraudShare   = 0.03
	simCustomers = 2000
)

var heldOutSeeds = []uint64{202, 303}

var simStart = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

type simEvent struct {
	at       time.Time
	inbound  bool
	amount   int64
	payee    *simPayee
	deviceAt time.Time // device first seen
	country  string
	fraud    bool
	typ      string
}

type simPayee struct {
	id      string
	created time.Time
}

type simCustomer struct {
	id      string
	since   time.Time
	tier    int
	limit   int64
	balance int64
	pre     []Activity // activity before simStart
	events  []simEvent
	typ     string // fraud typology, "" for none
}

type gen struct {
	r   *rand.Rand
	seq int
}

func (g *gen) i64(lo, hi int64) int64 { return lo + g.r.Int64N(hi-lo+1) }
func (g *gen) dur(lo, hi time.Duration) time.Duration {
	return lo + time.Duration(g.r.Int64N(int64(hi-lo)+1))
}
func (g *gen) p(x float64) bool { return g.r.Float64() < x }

func (g *gen) poisson(rate float64) int {
	l, k, p := math.Exp(-rate), 0, g.r.Float64()
	for p > l {
		k++
		p *= g.r.Float64()
	}
	return k
}
func (g *gen) id(prefix string) string {
	g.seq++
	return fmt.Sprintf("%s-%06d", prefix, g.seq)
}

// logAmount is log-uniform in [lo, hi] AED, in minor units.
func (g *gen) logAmount(lo, hi float64) int64 {
	f := lo * math.Pow(hi/lo, g.r.Float64())
	return int64(f) * aed
}

var foreign = []string{"GB", "IN", "PK", "NG", "RU", "US", "PH", "EG"}

const coolingOff = time.Hour

func (g *gen) customer(fraud bool) *simCustomer {
	c := &simCustomer{id: g.id("cust"), tier: 1 + g.r.IntN(3)}
	c.since = simStart.Add(-g.dur(30*day, 1500*day))
	c.limit = []int64{5000, 20000, 50000}[c.tier-1] * aed
	c.balance = g.logAmount(2000, 80000)
	home := []*simPayee{}
	for i := 0; i < 2+g.r.IntN(5); i++ {
		home = append(home, &simPayee{id: g.id("payee"), created: c.since.Add(g.dur(0, 20*day))})
	}
	device := c.since.Add(g.dur(0, 10*day))
	dormant := !fraud && g.p(0.02) && simStart.Sub(c.since) > 200*day
	if dormant {
		last := simStart.Add(-g.dur(100*day, 180*day))
		c.pre = append(c.pre, Activity{At: last, AmountMinor: 500 * aed})
		// one return to the account, often moving most of it elsewhere
		at := simStart.Add(g.dur(day, 50*day))
		amt := g.logAmount(50, 1500)
		if g.p(0.5) {
			amt = c.balance * g.i64(70, 100) / 100
		}
		c.events = append(c.events, simEvent{at: at, amount: amt, payee: home[0], deviceAt: device, country: "AE"})
		return c
	}
	// salary before the window, so ordinary customers are not dormant
	for m := -2; m < 0; m++ {
		c.pre = append(c.pre, Activity{At: simStart.AddDate(0, m, 25), AmountMinor: g.logAmount(5000, 40000)})
	}
	rate := 0.2 + g.r.Float64()*1.3
	travelDay, travelLen := -1, 0
	if g.p(0.05) {
		travelDay, travelLen = g.r.IntN(simDays-10), 3+g.r.IntN(5)
	}
	newPhoneDay := -1
	if g.p(0.05) {
		newPhoneDay = g.r.IntN(simDays)
	}
	nearLimitBiz := g.p(0.02)
	for d := 0; d < simDays; d++ {
		dayStart := simStart.Add(time.Duration(d) * day)
		if d%30 == 24 {
			c.events = append(c.events, simEvent{at: dayStart.Add(9 * time.Hour), inbound: true, amount: g.logAmount(5000, 40000)})
		}
		country := "AE"
		if travelDay >= 0 && d > travelDay && d <= travelDay+travelLen {
			country = foreign[g.r.IntN(len(foreign))]
		}
		dev := device
		if newPhoneDay >= 0 && d >= newPhoneDay {
			dev = dayStart.Add(8 * time.Hour)
		}
		n := g.poisson(rate)
		for i := 0; i < n; i++ {
			at := dayStart.Add(g.dur(8*time.Hour, 23*time.Hour))
			amt := g.logAmount(20, 1500)
			if g.p(0.03) {
				amt = g.logAmount(3000, 12000)
			}
			ctry := country
			if g.p(0.01) {
				ctry = foreign[g.r.IntN(len(foreign))] // VPN
			}
			c.events = append(c.events, simEvent{at: at, amount: amt, payee: home[g.r.IntN(len(home))], deviceAt: dev, country: ctry})
		}
		if g.p(0.05) { // bill day burst
			at := dayStart.Add(g.dur(18*time.Hour, 22*time.Hour))
			for i := 0; i < 3+g.r.IntN(4); i++ {
				c.events = append(c.events, simEvent{at: at.Add(g.dur(0, 30*time.Minute)), amount: g.logAmount(50, 800), payee: home[g.r.IntN(len(home))], deviceAt: dev, country: country})
			}
		}
		if g.p(1.0 / 30) { // a real new payee
			p := &simPayee{id: g.id("payee"), created: dayStart.Add(g.dur(8*time.Hour, 20*time.Hour))}
			wait := coolingOff + g.dur(0, 72*time.Hour)
			if g.p(0.1) {
				wait = coolingOff + g.dur(0, 14*time.Minute) // eager
			}
			amt := g.logAmount(50, 1500)
			if g.p(0.3) {
				amt = g.logAmount(2000, 9000)
			}
			c.events = append(c.events, simEvent{at: p.created.Add(wait), amount: amt, payee: p, deviceAt: dev, country: country})
			home = append(home, p)
		}
		if nearLimitBiz && g.p(0.1) {
			at := dayStart.Add(9 * time.Hour)
			for i := 0; i < 3; i++ {
				c.events = append(c.events, simEvent{at: at.Add(time.Duration(i) * 2 * time.Hour), amount: c.limit * g.i64(90, 99) / 100, payee: home[0], deviceAt: dev, country: country})
			}
		}
	}
	if !fraud {
		return c
	}
	g.plant(c, home, device)
	return c
}

// plant adds one fraud scenario. Roughly a third of each typology is a
// careful variant meant to evade the default thresholds.
func (g *gen) plant(c *simCustomer, home []*simPayee, device time.Time) {
	d := 10 + g.r.IntN(simDays-15)
	t := simStart.Add(time.Duration(d)*day + g.dur(9*time.Hour, 20*time.Hour))
	careful := g.p(0.3)
	add := func(at time.Time, amt int64, p *simPayee, dev time.Time, ctry string) {
		if amt <= 0 {
			amt = aed
		}
		c.events = append(c.events, simEvent{at: at, amount: amt, payee: p, deviceAt: dev, country: ctry, fraud: true, typ: c.typ})
	}
	switch x := g.r.Float64(); {
	case x < 0.35: // authorised push payment scam: the victim pays a new payee
		c.typ = "app_scam"
		p := &simPayee{id: g.id("payee"), created: t}
		if careful {
			at := t.Add(coolingOff + g.dur(2*time.Hour, 30*time.Hour))
			for i := 0; i < 2+g.r.IntN(3); i++ {
				add(at.Add(time.Duration(i)*day), g.logAmount(1500, 2900), p, device, "AE")
			}
			return
		}
		at := t.Add(coolingOff + g.dur(0, 10*time.Minute))
		add(at, min(g.logAmount(3000, 15000), c.balance*9/10), p, device, "AE")
		if g.p(0.5) {
			add(at.Add(g.dur(20*time.Minute, 2*time.Hour)), g.logAmount(2000, 8000), p, device, "AE")
		}
	case x < 0.60: // account takeover from a new device
		c.typ = "takeover"
		dev := t.Add(-g.dur(time.Minute, 30*time.Minute))
		ctry := foreign[g.r.IntN(len(foreign))]
		if careful || g.p(0.4) {
			ctry = "AE" // local fraudster or VPN to home
		}
		// the real customer was active at home shortly before
		c.events = append(c.events, simEvent{at: t.Add(-g.dur(10*time.Minute, 90*time.Minute)), amount: g.logAmount(20, 200), payee: home[0], deviceAt: device, country: "AE"})
		p := &simPayee{id: g.id("payee"), created: t}
		at := t.Add(coolingOff + g.dur(0, 3*time.Hour))
		hi := int64(10000)
		if careful {
			hi = 2900
			at = t.Add(day + g.dur(0, 6*time.Hour)) // waits a day: device no longer new
		}
		for i := 0; i < 1+g.r.IntN(3); i++ {
			add(at.Add(time.Duration(i)*10*time.Minute), g.logAmount(1000, float64(hi)), p, dev, ctry)
		}
	case x < 0.75: // mule fan-out burst
		c.typ = "mule_burst"
		n, span := 6+g.r.IntN(7), 30*time.Minute
		if careful {
			n, span = 4, 2*time.Hour
		}
		for i := 0; i < n; i++ {
			add(t.Add(g.dur(0, span)), g.logAmount(200, 2000), home[g.r.IntN(len(home))], device, "AE")
		}
	case x < 0.85: // probing just under the single limit
		c.typ = "limit_probe"
		lo, hi := int64(90), int64(99)
		if careful {
			lo, hi = 80, 89
		}
		for i := 0; i < 3+g.r.IntN(3); i++ {
			add(t.Add(g.dur(0, 12*time.Hour)), c.limit*g.i64(lo, hi)/100, home[g.r.IntN(len(home))], device, "AE")
		}
	default: // dormant account taken over and emptied
		c.typ = "dormant_drain"
		c.since = simStart.Add(-g.dur(400*day, 1500*day))
		c.pre = []Activity{{At: simStart.Add(-g.dur(100*day, 500*day)), AmountMinor: 300 * aed}}
		keep := c.events[:0]
		for _, e := range c.events { // the account was quiet: drop its ordinary activity
			if e.at.After(t) {
				keep = append(keep, e)
			}
		}
		c.events = keep
		dev := device
		if g.p(0.5) {
			dev = t.Add(-time.Hour)
		}
		pct := g.i64(75, 100)
		if careful {
			pct = g.i64(40, 65)
		}
		add(t, max(c.balance*pct/100, 2000*aed), home[0], dev, "AE")
	}
}

type tally struct {
	tp, fp, fn, tn int
}

func (t *tally) add(pred, fraud bool) {
	switch {
	case pred && fraud:
		t.tp++
	case pred:
		t.fp++
	case fraud:
		t.fn++
	default:
		t.tn++
	}
}

func (t tally) precision() float64 { return ratio(t.tp, t.tp+t.fp) }
func (t tally) recall() float64    { return ratio(t.tp, t.tp+t.fn) }
func (t tally) fpr() float64       { return ratio(t.fp, t.fp+t.tn) }

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

type simResult struct {
	intervene, hold tally             // payment level: outcome >= StepUp, >= Review
	byType          map[string][2]int // scenario level: caught (>= Review on any payment), total
	stepUpByType    map[string][2]int // scenario level: caught at >= StepUp
	outcomes        map[Outcome]int
	payments        int
}

func simulate(t testing.TB, seed uint64) simResult {
	t.Helper()
	g := &gen{r: rand.New(rand.NewPCG(seed, seed^0x5bd1e995))} // #nosec G404 -- synthetic data
	res := simResult{byType: map[string][2]int{}, stepUpByType: map[string][2]int{}, outcomes: map[Outcome]int{}}
	ctx := context.Background()
	for i := 0; i < simCustomers; i++ {
		c := g.customer(g.p(fraudShare))
		h := NewMemoryHistory()
		for _, a := range c.pre {
			h.Add(c.id, a)
		}
		e, err := New(DefaultConfig(), h)
		if err != nil {
			t.Fatal(err)
		}
		sort.SliceStable(c.events, func(i, j int) bool { return c.events[i].at.Before(c.events[j].at) })
		paid := map[string]bool{}
		var prevAt time.Time
		prevCountry := ""
		caught, caughtSU := false, false
		bal := c.balance
		for _, ev := range c.events {
			if ev.inbound {
				h.Add(c.id, Activity{At: ev.at, AmountMinor: ev.amount})
				bal += ev.amount
				continue
			}
			if ev.at.Before(ev.payee.created) {
				continue
			}
			p := PaymentContext{
				PaymentID: g.id("pay"), CustomerID: c.id, Kind: Outbound, Channel: ChannelApp, At: ev.at,
				AmountMinor: ev.amount, Currency: "AED", CustomerSince: c.since, KYCTier: c.tier,
				SingleLimitMinor: c.limit, BalanceMinor: max(bal, 0),
				Payee:   &Payee{ID: ev.payee.id, CreatedAt: ev.payee.created, AvailableAt: ev.payee.created.Add(coolingOff), FirstUse: !paid[ev.payee.id]},
				Session: &Session{DeviceFirstSeen: ev.deviceAt, Country: ev.country, PrevCountry: prevCountry, PrevSessionAt: prevAt},
			}
			if ev.at.Before(p.Payee.AvailableAt) {
				continue // payments refuses inside cooling-off before fraud runs
			}
			d, err := e.Decide(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			res.payments++
			res.outcomes[d.Outcome]++
			res.intervene.add(d.Outcome >= StepUp, ev.fraud)
			res.hold.add(d.Outcome >= Review, ev.fraud)
			if ev.fraud {
				caught = caught || d.Outcome >= Review
				caughtSU = caughtSU || d.Outcome >= StepUp
			}
			prevAt, prevCountry = ev.at, ev.country
			if d.Outcome != Block {
				h.Add(c.id, Activity{At: ev.at, AmountMinor: ev.amount, Outbound: true, PayeeID: ev.payee.id, PayeeCreatedAt: ev.payee.created})
				paid[ev.payee.id] = true
				bal -= ev.amount
			}
		}
		if c.typ != "" {
			v, w := res.byType[c.typ], res.stepUpByType[c.typ]
			v[1]++
			w[1]++
			if caught {
				v[0]++
			}
			if caughtSU {
				w[0]++
			}
			res.byType[c.typ], res.stepUpByType[c.typ] = v, w
		}
	}
	return res
}

func report(t *testing.T, name string, r simResult) {
	t.Logf("%s: %d payments, outcomes allow=%d step_up=%d review=%d block=%d", name, r.payments,
		r.outcomes[Allow], r.outcomes[StepUp], r.outcomes[Review], r.outcomes[Block])
	for _, x := range []struct {
		n string
		t tally
	}{{"intervene (>=step_up)", r.intervene}, {"hold (>=review)", r.hold}} {
		t.Logf("  %-22s precision=%.3f recall=%.3f fpr=%.4f (tp=%d fp=%d fn=%d)", x.n, x.t.precision(), x.t.recall(), x.t.fpr(), x.t.tp, x.t.fp, x.t.fn)
	}
	types := make([]string, 0, len(r.byType))
	for k := range r.byType {
		types = append(types, k)
	}
	sort.Strings(types)
	for _, k := range types {
		v, w := r.byType[k], r.stepUpByType[k]
		t.Logf("  scenario %-14s caught>=review %d/%d  caught>=step_up %d/%d", k, v[0], v[1], w[0], w[1])
	}
}

func merge(a, b simResult) simResult {
	add := func(x, y tally) tally { return tally{x.tp + y.tp, x.fp + y.fp, x.fn + y.fn, x.tn + y.tn} }
	out := simResult{intervene: add(a.intervene, b.intervene), hold: add(a.hold, b.hold), payments: a.payments + b.payments,
		byType: map[string][2]int{}, stepUpByType: map[string][2]int{}, outcomes: map[Outcome]int{}}
	for _, r := range []simResult{a, b} {
		for k, v := range r.byType {
			o := out.byType[k]
			out.byType[k] = [2]int{o[0] + v[0], o[1] + v[1]}
		}
		for k, v := range r.stepUpByType {
			o := out.stepUpByType[k]
			out.stepUpByType[k] = [2]int{o[0] + v[0], o[1] + v[1]}
		}
		for k, v := range r.outcomes {
			out.outcomes[k] += v
		}
	}
	return out
}

func TestSyntheticScenarios(t *testing.T) {
	if testing.Short() {
		t.Skip("synthetic evaluation")
	}
	report(t, fmt.Sprintf("tuning seed %d", tuningSeed), simulate(t, tuningSeed))
	var held simResult
	for i, s := range heldOutSeeds {
		r := simulate(t, s)
		if i == 0 {
			held = r
		} else {
			held = merge(held, r)
		}
	}
	report(t, fmt.Sprintf("held-out seeds %v", heldOutSeeds), held)

	// Floors below what the held-out set gives today: they catch a rule that
	// stops working or a change that floods customers with friction; they are
	// not targets.
	if r := held.intervene.recall(); r < 0.35 {
		t.Errorf("held-out intervene recall %.3f < 0.35", r)
	}
	if r := held.hold.recall(); r < 0.2 {
		t.Errorf("held-out hold recall %.3f < 0.2", r)
	}
	if p := held.hold.precision(); p < 0.05 {
		t.Errorf("held-out hold precision %.3f < 0.05", p)
	}
	if f := held.intervene.fpr(); f > 0.02 {
		t.Errorf("held-out intervene false-positive rate %.4f > 0.02", f)
	}
	if f := held.hold.fpr(); f > 0.005 {
		t.Errorf("held-out hold false-positive rate %.4f > 0.005", f)
	}
	// Determinism: the same seed gives the same result.
	a, b := simulate(t, heldOutSeeds[0]), simulate(t, heldOutSeeds[0])
	if a.intervene != b.intervene || a.hold != b.hold {
		t.Fatal("simulation is not deterministic")
	}
}
