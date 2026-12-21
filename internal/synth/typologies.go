package synth

import (
	"fmt"
	"math"
	"time"
)

type plan struct {
	typ  string
	inst int
	cs   []int // customer indexes
}

// count turns a prevalence into an instance count: at least one for a
// non-zero rate.
func count(rate float64, n int) int {
	if rate <= 0 {
		return 0
	}
	c := int(math.Round(rate * float64(n)))
	if c < 1 {
		c = 1
	}
	return c
}

func (g *gen) startDay() int { return 3 + g.rng.IntN(g.cfg.Days-10) }

// plan chooses which customers play which typology and adjusts their normal
// behaviour (dormant accounts go quiet, a payday customer has no normal rent).
func (g *gen) plan() error {
	p := g.cfg.Prevalence
	n := g.cfg.Customers
	perm := g.rng.Perm(n)
	next := 0
	take := func(k int) []int {
		out := perm[next : next+k]
		next += k
		return out
	}
	type spec struct {
		typ    string
		suspic bool
		n, per int
	}
	rings := count(p.Ring, n) / 4
	if p.Ring > 0 && rings < 1 {
		rings = 1
	}
	specs := []spec{
		{Structuring, true, count(p.Structuring, n), 1}, {Funnel, true, count(p.Funnel, n), 1},
		{Velocity, true, count(p.Velocity, n), 1}, {Ring, true, rings, 0},
		{Dormant, true, count(p.Dormant, n), 1}, {HNBusiness, false, count(p.HNBusiness, n), 1},
		{HNEid, false, count(p.HNEid, n), 1}, {HNNewLandlord, false, count(p.HNNewLandlord, n), 1},
	}
	need := 0
	for _, s := range specs {
		if s.per == 0 {
			need += s.n * 5
		} else {
			need += s.n
		}
	}
	if need > n/2 {
		return fmt.Errorf("prevalence needs %d of %d customers; at most half may be planted", need, n)
	}
	var plans []plan
	for _, s := range specs {
		for i := 0; i < s.n; i++ {
			k := s.per
			if k == 0 {
				k = 4 + g.rng.IntN(2)
			}
			cs := take(k)
			pl := plan{typ: s.typ, inst: g.newInstance(s.typ, s.suspic), cs: cs}
			role := "subject"
			switch s.typ {
			case Funnel:
				role = "mule_account"
			case Ring:
				role = "ring_member"
			}
			for _, ci := range cs {
				g.member(pl.inst, ci, role)
			}
			plans = append(plans, pl)
			c := g.custs[cs[0]]
			switch s.typ {
			case Dormant:
				c.activeTill = g.cfg.Days / 6
				if c.activeTill < 2 {
					c.activeTill = 2
				}
			case HNBusiness:
				c.rec.Occupation = "small_business_owner"
			case HNNewLandlord:
				c.rentDay, c.landlord = 0, -1
				d := g.cfg.Days / 3
				for d < g.cfg.Days-3 && g.day(d).Day() != c.salaryDay {
					d++
				}
				if d >= g.cfg.Days-3 {
					d = g.cfg.Days / 3
					for g.day(d).Day() > 28 {
						d++
					}
					c.salaryDay = g.day(d).Day()
				}
				c.hnPayDay, c.hnInst = d, pl.inst
			}
		}
	}
	g.plans = plans
	return nil
}

// plantEvents adds the labelled activity after normal activity exists.
func (g *gen) plantEvents() {
	for _, pl := range g.plans {
		switch pl.typ {
		case Structuring:
			g.structuring(pl)
		case Funnel:
			g.funnel(pl)
		case Velocity:
			g.velocity(pl)
		case Ring:
			g.ring(pl)
		case Dormant:
			g.dormant(pl)
		case HNBusiness:
			g.business(pl)
		case HNEid:
			g.eid(pl)
		}
	}
}

func (g *gen) freshPayee(ci int, ts time.Time, rel string) int {
	pt := g.externalParty()
	return g.newPayee(ci, pt.name, pt.iban, "person", rel, ts.Add(-5*time.Minute))
}

func (g *gen) structuring(pl plan) {
	ci := pl.cs[0]
	s, span := g.startDay(), 3+g.rng.IntN(4)
	var payers []party
	for k := 3 + g.rng.IntN(4); k > 0; k-- {
		payers = append(payers, g.externalParty())
	}
	t := g.cfg.ThresholdMinor
	var total int64
	for k := 14 + g.rng.IntN(11); k > 0; k-- {
		amt := roundTo(t*int64(880+g.rng.IntN(116))/1000, 1000)
		if amt >= t {
			amt = t - 1000
		}
		total += amt
		g.tag(g.plain(ci, g.diurnalTime(s+g.rng.IntN(span+1)), true, "transfer_in", "transfer", amt, payers[g.rng.IntN(len(payers))]), pl.inst, "structured_in")
	}
	if g.rng.IntN(2) == 0 {
		ts := g.between(s+span+1, 10, 18)
		pi := g.freshPayee(ci, ts, "other")
		g.tag(g.payeeOut(ci, pi, ts, "transfer_out", roundTo(total*7/10, 10000)), pl.inst, "cashout")
	}
}

func (g *gen) funnel(pl plan) {
	ci := pl.cs[0]
	s := g.startDay()
	var payers []party
	for k := 2 + g.rng.IntN(3); k > 0; k-- {
		payers = append(payers, g.externalParty())
	}
	t := g.at(s, 9, 0, 0).Add(time.Duration(g.rng.IntN(120)) * time.Minute)
	pi := g.freshPayee(ci, t.Add(30*time.Minute), "other")
	for r := 3 + g.rng.IntN(3); r > 0; r-- {
		in := roundTo(aed(g.uniform(25000, 90000)), 10000)
		g.tag(g.plain(ci, t, true, "transfer_in", "transfer", in, payers[g.rng.IntN(len(payers))]), pl.inst, "funnel_in")
		out := roundTo(in*int64(90+g.rng.IntN(8))/100, 10000)
		g.tag(g.payeeOut(ci, pi, t.Add(time.Duration(20+g.rng.IntN(160))*time.Minute), "transfer_out", out), pl.inst, "funnel_out")
		t = t.Add(time.Duration(6+g.rng.IntN(11)) * time.Hour)
	}
}

func (g *gen) velocity(pl plan) {
	ci := pl.cs[0]
	c := g.custs[ci]
	s := g.startDay()
	g.tag(g.plain(ci, g.at(s, 8, 0, 0), true, "transfer_in", "transfer", aed(g.uniform(40000, 70000)), g.externalParty()), pl.inst, "funding")
	var targets []int
	for _, pi := range c.payees {
		if pi != c.landlord && pi != c.utility {
			targets = append(targets, pi)
		}
	}
	for k := 45 + g.rng.IntN(46); k > 0; k-- {
		ts := g.between(s, 9, 21)
		if g.rng.IntN(10) < 7 {
			g.tag(g.card(ci, ts, 30, 400), pl.inst, "burst")
		} else {
			g.tag(g.payeeOut(ci, targets[g.rng.IntN(len(targets))], ts, "transfer_out", aed(g.uniform(100, 600))), pl.inst, "burst")
		}
	}
}

func (g *gen) ring(pl plan) {
	k := len(pl.cs)
	amount := aed([]int64{5000, 10000, 20000, 25000}[g.rng.IntN(4)])
	s := g.startDay()
	t := g.at(s, 10, 0, 0)
	g.tag(g.plain(pl.cs[0], t.Add(-time.Hour), true, "transfer_in", "transfer", amount, g.externalParty()), pl.inst, "funding")
	pay := make([]int, k)
	for i := range pay {
		pay[i] = -1
	}
	for h := 0; h < (3+g.rng.IntN(3))*k; h++ {
		from, to := h%k, (h+1)%k
		if pay[from] < 0 {
			nx := g.custs[pl.cs[to]]
			pay[from] = g.newPayee(pl.cs[from], nx.rec.FullName, nx.iban, "person", "other", t.Add(-time.Minute))
		}
		out := g.tag(g.payeeOut(pl.cs[from], pay[from], t, "transfer_out", amount), pl.inst, "ring_hop")
		fc := g.custs[pl.cs[from]]
		in := g.tag(g.plain(pl.cs[to], t.Add(2*time.Second), true, "transfer_in", "transfer", amount, party{fc.iban, fc.rec.FullName}), pl.inst, "ring_hop")
		in.dep = out
		t = t.Add(time.Duration(1+g.rng.IntN(4)) * time.Hour)
	}
}

func (g *gen) dormant(pl plan) {
	ci := pl.cs[0]
	b := g.cfg.Days - 6
	total := aed(g.uniform(20000, 70000))
	ins := 2 + g.rng.IntN(3)
	for i := 0; i < ins; i++ {
		g.tag(g.plain(ci, g.between(b, 9, 14), true, "transfer_in", "transfer", total/int64(ins), g.externalParty()), pl.inst, "reactivation_in")
	}
	outs := 3 + g.rng.IntN(4)
	each := total / int64(ins) * int64(ins) * 9 / 10 / int64(outs) / 10000 * 10000
	for i := 0; i < outs; i++ {
		ts := g.at(b, 15, 0, 0).Add(time.Duration(g.rng.IntN(30*60)) * time.Minute)
		g.tag(g.payeeOut(ci, g.freshPayee(ci, ts, "other"), ts, "transfer_out", each), pl.inst, "reactivation_out")
	}
}

func (g *gen) business(pl plan) {
	ci := pl.cs[0]
	pool := make([]party, 120)
	for i := range pool {
		pool[i] = g.externalParty()
	}
	for d := 0; d < g.cfg.Days; d++ {
		for k := g.poisson(6 * weekday[int(g.day(d).Weekday())]); k > 0; k-- {
			amt := int64(8000 * math.Exp(0.8*g.rng.NormFloat64()))
			amt = roundTo(min(max(amt, 500), 250000), 100)
			g.tag(g.plain(ci, g.diurnalTime(d), true, "transfer_in", "transfer", amt, pool[g.rng.IntN(len(pool))]), pl.inst, "sale")
		}
	}
}

func (g *gen) eid(pl plan) {
	ci := pl.cs[0]
	c := g.custs[ci]
	e := 2 + g.rng.IntN(g.cfg.Days-5)
	g.tag(g.plain(ci, g.at(e, 9, 0, 0), true, "transfer_in", "transfer", aed(g.uniform(8000, 20000)), c.employer), pl.inst, "bonus")
	for k := 20 + g.rng.IntN(21); k > 0; k-- {
		g.tag(g.card(ci, g.diurnalTime(e+g.rng.IntN(3)), 100, 1500), pl.inst, "eid_spend")
	}
	var fam []int
	for _, pi := range c.payees {
		if g.payees[pi].Relationship == "family" || g.payees[pi].Relationship == "friend" {
			fam = append(fam, pi)
		}
	}
	for k := 3 + g.rng.IntN(4); k > 0; k-- {
		g.tag(g.payeeOut(ci, fam[g.rng.IntN(len(fam))], g.diurnalTime(e+g.rng.IntN(3)), "transfer_out", aed(g.uniform(5, 30)*100)), pl.inst, "eid_gift")
	}
}

// newLandlordEpisode: a legitimate rapid outflow of most of a salary to a
// brand-new payee (a deposit to a new landlord). It looks like a funnel.
func (g *gen) newLandlordEpisode(ci int, salaryTS time.Time, salary int64) {
	ts := salaryTS.Add(time.Duration(30+g.rng.IntN(90)) * time.Minute)
	pi := g.newPayee(ci, g.businessName(), g.newIBAN(g.otherBank()), "business", "landlord", ts.Add(-5*time.Minute))
	g.tag(g.payeeOut(ci, pi, ts, "transfer_out", roundTo(salary*int64(70+g.rng.IntN(16))/100, 10000)), g.custs[ci].hnInst, "deposit_out")
}
