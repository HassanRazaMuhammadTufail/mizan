package synth

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
)

var dubai = time.FixedZone("GST", 4*3600)

type party struct{ iban, name string }

type cust struct {
	rec        Customer
	income     int64 // true monthly income, minor units
	salaryDay  int
	rentDay    int
	rent       int64
	utilDay    int
	util       int64
	landlord   int // payee index or -1
	utility    int // payee index or -1
	payees     []int
	contacts   []party
	employer   party
	activeTill int // normal activity only on days < activeTill
	iban       string
	opening    int64
	hnPayDay   int // day index whose salary starts the new-landlord episode, or -1
	hnInst     int
}

type instance struct {
	id        string
	typology  string
	suspic    bool
	customers []int
	roles     []string
}

type cand struct {
	ts       time.Time
	acct     int
	in       bool
	kind     string
	channel  string
	amt      int64
	cp       party
	payee    string
	merchant string
	inst     int // instance index or -1
	role     string
	dep      *cand // dropped when dep is dropped (the other leg of an internal transfer)
	seq      int
	dropped  bool
}

type gen struct {
	cfg    Config
	rng    *rand.Rand
	start  time.Time
	custs  []*cust
	payees []Payee
	cands  []*cand
	insts  []*instance
	plans  []plan
	used   map[string]bool
	err    error
}

// diurnal is the relative card/transfer activity per local hour.
var diurnal = []float64{1, 1, 1, 1, 1, 2, 4, 8, 12, 14, 15, 16, 16, 15, 14, 14, 15, 17, 19, 20, 18, 12, 6, 3}
var diurnalTotal = func() float64 {
	t := 0.0
	for _, w := range diurnal {
		t += w
	}
	return t
}()

// weekday multipliers on card activity, Sunday first.
var weekday = []float64{1.1, 0.9, 0.9, 0.9, 1.0, 1.2, 1.3}

var occupations = []struct {
	name   string
	lo, hi int64 // monthly income, whole AED
}{
	{"driver", 2500, 4500}, {"retail_assistant", 3000, 6000}, {"student", 1000, 3000},
	{"nurse", 7000, 14000}, {"teacher", 8000, 16000}, {"accountant", 9000, 20000},
	{"engineer", 12000, 30000}, {"sales_manager", 15000, 35000}, {"physician", 25000, 60000},
	{"executive", 35000, 90000},
}

var bandEdges = []int64{0, 3000, 5000, 10000, 20000, 50000, 0}

var merchants = []struct {
	cat   string
	names []string
}{
	{"grocery", []string{"Dune Grocers", "Palm Mart", "Oasis Fresh"}},
	{"restaurant", []string{"Saffron Table", "Harbour Grill", "Date & Fig Cafe"}},
	{"fuel", []string{"Desert Fuel", "Highway Fuel"}},
	{"transport", []string{"MetroLink Fares", "CityRide"}},
	{"online", []string{"Bazaar Online", "StreamBox", "AppStore Fictional"}},
	{"pharmacy", []string{"Wellness Pharmacy", "CareDrop"}},
	{"fashion", []string{"Loom & Thread", "Sandal Street"}},
	{"entertainment", []string{"Reel Cinema", "Splash Park"}},
}

// Validate checks parameters against the limits.
func (c Config) Validate() error {
	switch {
	case c.Customers < MinCustomers || c.Customers > MaxCustomers:
		return fmt.Errorf("customers must be %d..%d", MinCustomers, MaxCustomers)
	case c.Days < MinDays || c.Days > MaxDays:
		return fmt.Errorf("days must be %d..%d", MinDays, MaxDays)
	case c.Customers*c.Days > MaxCustomerDays:
		return fmt.Errorf("customers x days must be at most %d", MaxCustomerDays)
	case c.ThresholdMinor < 0:
		return errors.New("threshold must not be negative")
	}
	return nil
}

func (g *gen) fail(err error) {
	if g.err == nil {
		g.err = err
	}
}

func (g *gen) newIBAN(bank string) string {
	for {
		acct := fmt.Sprintf("%016d", g.rng.Uint64N(10000000000000000))
		v, err := iban.New("AE", bank, acct)
		if err != nil {
			g.fail(err)
			return ""
		}
		if !g.used[v.Electronic()] {
			g.used[v.Electronic()] = true
			return v.Electronic()
		}
	}
}

// otherBank returns the code of one of nine fictional other banks.
func (g *gen) otherBank() string { return fmt.Sprintf("%d", 990+g.rng.IntN(9)) }

func (g *gen) externalParty() party {
	_, _, full := g.personName()
	return party{iban: g.newIBAN(g.otherBank()), name: full}
}

func (g *gen) day(d int) time.Time { return g.start.AddDate(0, 0, d) }

// at returns the local time on day d at the given hour/minute/second.
func (g *gen) at(d, h, m, s int) time.Time {
	t := g.day(d)
	return time.Date(t.Year(), t.Month(), t.Day(), h, m, s, 0, dubai)
}

// diurnalTime returns a time on day d with the hour drawn from the diurnal curve.
func (g *gen) diurnalTime(d int) time.Time {
	r := g.rng.Float64() * diurnalTotal
	h := 0
	for i, w := range diurnal {
		if r < w {
			h = i
			break
		}
		r -= w
	}
	return g.at(d, h, g.rng.IntN(60), g.rng.IntN(60))
}

// between returns a uniformly random time on day d between hours h0 and h1.
func (g *gen) between(d, h0, h1 int) time.Time {
	secs := g.rng.IntN((h1 - h0) * 3600)
	return g.at(d, h0, 0, 0).Add(time.Duration(secs) * time.Second)
}

func (g *gen) uniform(lo, hi int64) int64 { return lo + g.rng.Int64N(hi-lo+1) }

func aed(x int64) int64 { return x * 100 }

// roundTo rounds a minor-unit amount to a multiple of step, at least step.
func roundTo(v, step int64) int64 {
	r := (v + step/2) / step * step
	if r < step {
		r = step
	}
	return r
}

func (g *gen) poisson(l float64) int {
	lim, p, k := math.Exp(-l), 1.0, 0
	for {
		p *= g.rng.Float64()
		if p <= lim {
			return k
		}
		k++
	}
}

func (g *gen) plain(acct int, ts time.Time, in bool, kind, channel string, amt int64, cp party) *cand {
	c := &cand{ts: ts, acct: acct, in: in, kind: kind, channel: channel, amt: amt, cp: cp, inst: -1, seq: len(g.cands)}
	g.cands = append(g.cands, c)
	return c
}

// tag marks a candidate as part of an instance.
func (g *gen) tag(c *cand, inst int, role string) *cand {
	c.inst, c.role = inst, role
	return c
}

func (g *gen) newPayee(ci int, name, ib, kind, rel string, created time.Time) int {
	g.payees = append(g.payees, Payee{
		ID: fmt.Sprintf("p%06d", len(g.payees)+1), CustomerID: g.custs[ci].rec.ID,
		Name: name, IBAN: ib, Kind: kind, Relationship: rel, CreatedAt: created.UTC().Format(time.RFC3339),
	})
	idx := len(g.payees) - 1
	g.custs[ci].payees = append(g.custs[ci].payees, idx)
	return idx
}

func (g *gen) payeeOut(ci, pi int, ts time.Time, kind string, amt int64) *cand {
	p := g.payees[pi]
	c := g.plain(ci, ts, false, kind, "transfer", amt, party{p.IBAN, p.Name})
	c.payee = p.ID
	return c
}

func (g *gen) newInstance(typ string, suspicious bool) int {
	g.insts = append(g.insts, &instance{id: fmt.Sprintf("i%05d", len(g.insts)+1), typology: typ, suspic: suspicious})
	return len(g.insts) - 1
}

func (g *gen) member(inst, ci int, role string) {
	in := g.insts[inst]
	in.customers = append(in.customers, ci)
	in.roles = append(in.roles, role)
}

func bandOf(income int64) (string, int64, int64) {
	a := income / 100
	for i := 0; i+1 < len(bandEdges); i++ {
		lo, hi := bandEdges[i], bandEdges[i+1]
		if a >= lo && (hi == 0 || a < hi) {
			if hi == 0 {
				return fmt.Sprintf("AED %d+", lo), aed(lo), 0
			}
			return fmt.Sprintf("AED %d-%d", lo, hi), aed(lo), aed(hi)
		}
	}
	return "", 0, 0
}

func (g *gen) buildPopulation() {
	for i := 0; i < g.cfg.Customers; i++ {
		occ := occupations[g.rng.IntN(len(occupations))]
		income := aed(g.uniform(occ.lo, occ.hi))
		c := &cust{income: income, landlord: -1, utility: -1, hnPayDay: -1, activeTill: g.cfg.Days}
		gn, fn, full := g.personName()
		opened := g.start.AddDate(0, 0, -int(g.uniform(30, 1500)))
		c.rec = Customer{
			ID: fmt.Sprintf("c%06d", i+1), GivenName: gn, FamilyName: fn, FullName: full,
			Nationality: g.nationality(), BirthYear: 1960 + g.rng.IntN(45),
			Occupation: occ.name, Status: "active", CreatedAt: opened.UTC().Format(time.RFC3339),
		}
		c.rec.DeclaredIncomeBand, c.rec.DeclaredIncomeMin, c.rec.DeclaredIncomeMax = bandOf(income)
		switch {
		case income < aed(6000):
			c.rec.Tier = "basic"
		case income >= aed(25000):
			c.rec.Tier = "premium"
		default:
			c.rec.Tier = "standard"
		}
		if g.rng.IntN(10) == 0 {
			c.rec.Tier = []string{"basic", "standard", "premium"}[g.rng.IntN(3)]
		}
		c.iban = g.newIBAN(iban.MizanBankCode)
		c.opening = roundTo(income*int64(50+g.rng.IntN(250))/100, 100)
		c.salaryDay = 25 + g.rng.IntN(4)
		c.employer = party{g.newIBAN("990"), g.businessName()}
		g.custs = append(g.custs, c)
		if g.rng.IntN(100) < 60 {
			c.rentDay = 1 + g.rng.IntN(5)
			c.rent = roundTo(income*int64(25+g.rng.IntN(11))/100, 10000)
			c.landlord = g.newPayee(i, g.businessName(), g.newIBAN(g.otherBank()), "business", "landlord", opened)
		}
		c.utilDay = 8 + g.rng.IntN(8)
		c.util = aed(g.uniform(250, 900))
		c.utility = g.newPayee(i, "Fictional Utilities Authority", g.newIBAN("998"), "business", "utility", opened)
		for k := 1 + g.rng.IntN(3); k > 0; k-- {
			_, _, nm := g.personName()
			rel := "family"
			if g.rng.IntN(3) == 0 {
				rel = "friend"
			}
			g.newPayee(i, nm, g.newIBAN(g.otherBank()), "person", rel, opened)
		}
		for k := 2 + g.rng.IntN(2); k > 0; k-- {
			c.contacts = append(c.contacts, g.externalParty())
		}
	}
}

// normal generates ordinary activity for one customer.
func (g *gen) normal(ci int) {
	c := g.custs[ci]
	for d := 0; d < c.activeTill && d < g.cfg.Days; d++ {
		date := g.day(d)
		if date.Day() == c.salaryDay {
			amt := roundTo(c.income*int64(98+g.rng.IntN(5))/100, 100)
			s := g.plain(ci, g.between(d, 8, 11), true, "salary", "wps", amt, c.employer)
			if c.hnPayDay == d {
				g.tag(s, c.hnInst, "salary")
				g.newLandlordEpisode(ci, s.ts, amt)
			}
		}
		if c.rentDay > 0 && date.Day() == c.rentDay {
			g.payeeOut(ci, c.landlord, g.between(d, 9, 21), "rent", c.rent)
		}
		if date.Day() == c.utilDay && g.rng.IntN(10) < 8 {
			g.payeeOut(ci, c.utility, g.between(d, 9, 21), "utility", c.util)
		}
		lambda := (0.5 + 0.5*math.Min(float64(c.income)/2000000, 1.5)) * weekday[int(date.Weekday())]
		for k := g.poisson(lambda); k > 0; k-- {
			g.card(ci, g.diurnalTime(d), 0, 0)
		}
		if g.rng.IntN(20) == 0 {
			pi := c.payees[g.rng.IntN(len(c.payees))]
			if pi != c.landlord && pi != c.utility {
				g.payeeOut(ci, pi, g.diurnalTime(d), "transfer_out", roundTo(c.income*int64(1+g.rng.IntN(8))/100, 5000))
			}
		}
		if g.rng.IntN(30) == 0 {
			g.plain(ci, g.diurnalTime(d), true, "transfer_in", "transfer", roundTo(aed(g.uniform(100, 1500)), 5000), c.contacts[g.rng.IntN(len(c.contacts))])
		}
	}
}

// card appends a card spend. When hi (AED) is non-zero the amount is uniform
// in [lo, hi] AED; otherwise it is log-normal around an income-scaled median.
func (g *gen) card(ci int, ts time.Time, lo, hi int64) *cand {
	c := g.custs[ci]
	var amt int64
	if hi > 0 {
		amt = aed(g.uniform(lo, hi))
	} else {
		median := 25 + float64(c.income)/100/150
		amt = int64(median * math.Exp(0.9*g.rng.NormFloat64()) * 100)
		if amt < 300 {
			amt = 300
		}
	}
	m := merchants[g.rng.IntN(len(merchants))]
	x := g.plain(ci, ts, false, "card", "card", amt, party{name: m.names[g.rng.IntN(len(m.names))]})
	x.merchant = m.cat
	return x
}

// Generate builds the dataset for a configuration.
func Generate(cfg Config) (*Dataset, error) {
	if cfg.Prevalence == (Prevalence{}) {
		cfg.Prevalence = DefaultPrevalence()
	}
	if cfg.ThresholdMinor == 0 {
		cfg.ThresholdMinor = aed(10000)
	}
	if cfg.Start.IsZero() {
		cfg.Start = time.Date(2026, 1, 1, 0, 0, 0, 0, dubai)
	}
	cfg.Start = time.Date(cfg.Start.Year(), cfg.Start.Month(), cfg.Start.Day(), 0, 0, 0, 0, dubai)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	g := &gen{cfg: cfg, rng: rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0x9e3779b97f4a7c15)), start: cfg.Start, used: map[string]bool{}} // #nosec G404 -- synthetic data
	g.buildPopulation()
	if err := g.plan(); err != nil {
		return nil, err
	}
	for i := range g.custs {
		g.normal(i)
	}
	g.plantEvents()
	if g.err != nil {
		return nil, g.err
	}
	return g.finish(), nil
}

// finish orders candidates, applies the no-overdraft rule and builds records.
func (g *gen) finish() *Dataset {
	sort.SliceStable(g.cands, func(i, j int) bool {
		if !g.cands[i].ts.Equal(g.cands[j].ts) {
			return g.cands[i].ts.Before(g.cands[j].ts)
		}
		return g.cands[i].seq < g.cands[j].seq
	})
	ds := &Dataset{Config: g.cfg, Payees: g.payees}
	bal := make([]int64, len(g.custs))
	for i, c := range g.custs {
		bal[i] = c.opening
		ds.Customers = append(ds.Customers, c.rec)
		ds.Accounts = append(ds.Accounts, Account{
			ID: fmt.Sprintf("a%06d", i+1), CustomerID: c.rec.ID, IBAN: c.iban, Currency: "AED",
			OpenedAt: c.rec.CreatedAt, OpeningBalanceMinor: c.opening,
		})
	}
	type win struct{ lo, hi time.Time }
	wins := make([]win, len(g.insts))
	kept := make([]*cand, 0, len(g.cands))
	for _, c := range g.cands {
		if (c.dep != nil && c.dep.dropped) || (!c.in && c.amt > bal[c.acct]) {
			c.dropped = true
			ds.DroppedForBalance++
			continue
		}
		if c.in {
			bal[c.acct] += c.amt
		} else {
			bal[c.acct] -= c.amt
		}
		dir := "out"
		if c.in {
			dir = "in"
		}
		ds.Transactions = append(ds.Transactions, Transaction{
			ID: fmt.Sprintf("t%08d", len(ds.Transactions)+1), Timestamp: c.ts.UTC().Format(time.RFC3339),
			AccountID: ds.Accounts[c.acct].ID, CustomerID: g.custs[c.acct].rec.ID, Direction: dir,
			Kind: c.kind, Channel: c.channel, AmountMinor: c.amt, Currency: "AED", BalanceAfterMinor: bal[c.acct],
			CounterpartyIBAN: c.cp.iban, CounterpartyName: c.cp.name, PayeeID: c.payee, MerchantCategory: c.merchant,
		})
		kept = append(kept, c)
		if c.inst >= 0 {
			w := &wins[c.inst]
			if w.lo.IsZero() || c.ts.Before(w.lo) {
				w.lo = c.ts
			}
			if c.ts.After(w.hi) {
				w.hi = c.ts
			}
		}
	}
	// Labels per instance: its customers first, then its transactions in time order.
	txByInst := make([][]int, len(g.insts))
	for k, c := range kept {
		if c.inst >= 0 {
			txByInst[c.inst] = append(txByInst[c.inst], k)
		}
	}
	for ii, in := range g.insts {
		if len(txByInst[ii]) == 0 {
			continue
		}
		ws, we := wins[ii].lo.UTC().Format(time.RFC3339), wins[ii].hi.UTC().Format(time.RFC3339)
		emit := func(entity, id, cust, role string) {
			ds.Labels = append(ds.Labels, Label{
				ID: fmt.Sprintf("l%07d", len(ds.Labels)+1), Entity: entity, EntityID: id, CustomerID: cust,
				Typology: in.typology, Suspicious: in.suspic, InstanceID: in.id, Role: role, WindowStart: ws, WindowEnd: we,
			})
		}
		for j, ci := range in.customers {
			emit("customer", g.custs[ci].rec.ID, g.custs[ci].rec.ID, in.roles[j])
		}
		for _, k := range txByInst[ii] {
			t := ds.Transactions[k]
			emit("transaction", t.ID, t.CustomerID, kept[k].role)
		}
	}
	return ds
}
