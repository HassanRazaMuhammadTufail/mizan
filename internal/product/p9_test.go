package product_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

func TestWakalaTrueUp(t *testing.T) {
	w := product.WakalaSavingsV1(&product.MemoryBook{})
	for name, c := range map[string]struct {
		expected, actual, per int64
		want                  product.TrueUp
	}{
		// The design note's January: excess 637, PER 191.1 -> 191, IRR 63.7
		// -> 64, incentive 382.
		"excess": {2760, 3397, 0, product.TrueUp{Expected: 2760, Actual: 3397, ToPER: 191, ToIRR: 64, Incentive: 382, Customer: 2760}},
		// February: shortfall 713, the PER (191) makes part of it good.
		"shortfall beyond the PER": {3088, 2375, 191, product.TrueUp{Expected: 3088, Actual: 2375, Shortfall: 713, FromPER: 191, Customer: 2566}},
		"shortfall within the PER": {3088, 3000, 191, product.TrueUp{Expected: 3088, Actual: 3000, Shortfall: 88, FromPER: 88, Customer: 3088}},
		"pool earned nothing":      {100, 0, 0, product.TrueUp{Expected: 100, Shortfall: 100, Customer: 0}},
		"exactly expected":         {500, 500, 7, product.TrueUp{Expected: 500, Actual: 500, Customer: 500}},
	} {
		got, err := w.TrueUp(c.expected, c.actual, c.per)
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v err %v, want %+v", name, got, err, c.want)
		}
	}
	// Both shares round half-even up: 1.5 -> 2 each, capped at the excess.
	half, _ := money.NewRate(1, 2)
	w.PERShare, w.IRRShare = half, half
	got, err := w.TrueUp(0, 3, 0)
	if err != nil || got.ToPER != 2 || got.ToIRR != 1 || got.Incentive != 0 {
		t.Errorf("capped shares: %+v err %v", got, err)
	}
	if _, err := w.TrueUp(-1, 0, 0); err == nil {
		t.Error("accepted a negative expected profit")
	}
}

// wakalaEntries is the savings account of the design note's example, as
// the ledger lists it: deposit, January's payout, the February deposit and
// withdrawal, February's payout (2 March).
func wakalaEntries() []ledgerclient.Entry {
	cr, dr := ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, ledgerv1.EntrySide_ENTRY_SIDE_DEBIT
	return []ledgerclient.Entry{
		{Side: cr, Amount: 1_000_000, EffectiveDate: product.Date(2026, 12, 31)},
		{Side: cr, Amount: 2760, EffectiveDate: product.Date(2027, 1, 31)},
		{Side: cr, Amount: 500_000, EffectiveDate: product.Date(2027, 2, 10)},
		{Side: dr, Amount: 300_000, EffectiveDate: product.Date(2027, 2, 20)},
		{Side: cr, Amount: 2566, EffectiveDate: product.Date(2027, 3, 2)},
	}
}

func exampleBook(t *testing.T, febPool string) *product.MemoryBook {
	t.Helper()
	b := &product.MemoryBook{}
	for _, m := range []product.WakalaMonth{
		{Month: "2027-01", ExpectedRate: "0.0325", PublishedOn: "2026-12-20", PoolReturn: "0.04"},
		{Month: "2027-02", ExpectedRate: "0.0325", PublishedOn: "2027-01-20", PoolReturn: febPool},
		{Month: "2027-03", ExpectedRate: "0.03", PublishedOn: "2027-02-20"},
	} {
		if err := b.SetWakalaMonth(m); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func TestWakalaPlanHandWorked(t *testing.T) {
	es := wakalaEntries()
	plan := func(b *product.MemoryBook, m, d int, closing bool) product.WakalaPlan {
		t.Helper()
		p, err := product.WakalaSavingsV1(b).Plan(es, "AED", product.Date(2027, 1, 1).AddDate(0, m-1, d-1), closing)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	undeclared, declared := exampleBook(t, ""), exampleBook(t, "0.025")

	// 31 January: true-up with an excess, payout of the expected profit.
	p := plan(undeclared, 1, 31, false)
	if len(p.Months) != 2 || p.Months[1].Expected != 2760 || p.Months[1].Payout != 2760 ||
		p.Months[1].TrueUp == nil || p.Months[1].TrueUp.ToPER != 191 || p.Months[1].TrueUp.ToIRR != 64 ||
		p.Outstanding != 0 || p.PER != 191 || p.IRR != 64 {
		t.Errorf("31 Jan plan %+v", p)
	}
	// 28 February, pool return not declared: the month stays in the payable.
	p = plan(undeclared, 2, 28, false)
	if p.Months[1].Expected != 3088 || p.Months[1].Payout != 0 || p.Outstanding != 3088 || p.PER != 191 {
		t.Errorf("28 Feb plan %+v", p)
	}
	// 2 March, declared: shortfall 713, PER draw 191, payout 2,566; March
	// 1-2 outstanding at 3% on 1,202,760: 197.71 -> 198.
	p = plan(declared, 3, 2, false)
	feb := p.Months[0]
	if feb.TrueUp == nil || feb.TrueUp.Actual != 2375 || feb.TrueUp.Shortfall != 713 || feb.TrueUp.FromPER != 191 ||
		feb.Payout != 2566 || p.Outstanding != 198 || p.PER != 0 || p.IRR != 64 {
		t.Errorf("2 Mar plan %+v", p)
	}
	// Closure on 15 March: March 1-15 at 3%, 1,485.60 -> 1,486, paid pro rata.
	p = plan(declared, 3, 15, true)
	if p.Months[1].Payout != 1486 || p.Months[1].TrueUp != nil || p.Outstanding != 0 || p.IRR != 64 {
		t.Errorf("closure plan %+v", p)
	}
	// Closure while February waits for its pool return: paid at expected.
	p = plan(undeclared, 3, 15, true)
	if p.Months[0].Payout != 3088 || p.Months[0].TrueUp != nil || p.PER != 191 {
		t.Errorf("closure before the pool return %+v", p)
	}
	// An older month never declared, or a month without a published rate,
	// is an error, not a guess.
	if _, err := product.WakalaSavingsV1(undeclared).Plan(es, "AED", product.Date(2027, 4, 30), false); !errors.Is(err, product.ErrRates) {
		t.Errorf("February never declared: err %v", err)
	}
	if _, err := product.WakalaSavingsV1(declared).Plan(es, "AED", product.Date(2027, 4, 1), false); !errors.Is(err, product.ErrRates) {
		t.Errorf("no April rate: err %v", err)
	}
}

func TestWakalaMonthPublication(t *testing.T) {
	b := &product.MemoryBook{}
	jan := product.WakalaMonth{Month: "2027-01", ExpectedRate: "0.0325", PublishedOn: "2026-12-31"}
	if err := b.SetWakalaMonth(jan); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]product.WakalaMonth{
		"published on the first":  {Month: "2027-02", ExpectedRate: "0.03", PublishedOn: "2027-02-01"},
		"bad month":               {Month: "Feb 2027", ExpectedRate: "0.03", PublishedOn: "2027-01-01"},
		"bad rate":                {Month: "2027-02", ExpectedRate: "3.25%", PublishedOn: "2027-01-01"},
		"negative pool return":    {Month: "2027-02", ExpectedRate: "0.03", PublishedOn: "2027-01-01", PoolReturn: "-0.01"},
		"expected rate changed":   {Month: "2027-01", ExpectedRate: "0.04", PublishedOn: "2026-12-31"},
		"published date changed":  {Month: "2027-01", ExpectedRate: "0.0325", PublishedOn: "2026-12-30"},
		"rate above 100 per cent": {Month: "2027-02", ExpectedRate: "1.5", PublishedOn: "2027-01-01"},
	} {
		if err := b.SetWakalaMonth(m); !errors.Is(err, product.ErrRates) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	jan.PoolReturn = "0.04"
	if err := b.SetWakalaMonth(jan); err != nil {
		t.Fatalf("declaring the pool return: %v", err)
	}
	jan.PoolReturn = "0.05"
	if err := b.SetWakalaMonth(jan); !errors.Is(err, product.ErrRates) {
		t.Errorf("pool return changed after declaration: %v", err)
	}
	if got, ok := b.WakalaMonth(product.Date(2027, 1, 1)); !ok || got.PoolReturn != "0.04" {
		t.Errorf("January %+v %v", got, ok)
	}
}

func TestLoadBookWithRates(t *testing.T) {
	id, cust := uuid.NewString(), uuid.NewString()
	b, err := product.LoadBook(strings.NewReader(`{"contracts":[{"id":"` + id + `","product":"wakala_savings","customer_id":"` + cust +
		`","currency":"AED","wakala":{"customer_account_id":"` + cust + `","close_on":"2027-03-15"}}],` +
		`"wakala_months":[{"month":"2027-01","expected_rate":"0.0325","published_on":"2026-12-20","pool_return":"0.04"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	cs, _ := b.Contracts(t.Context())
	if len(cs) != 1 || cs[0].Wakala == nil || cs[0].Wakala.CloseOn != "2027-03-15" {
		t.Fatalf("contracts %+v", cs)
	}
	if m, ok := b.WakalaMonth(product.Date(2027, 1, 1)); !ok || m.PoolReturn != "0.04" {
		t.Fatalf("month %+v %v", m, ok)
	}
	for _, bad := range []string{
		`{"contracts":[],"wakala_months":[{"month":"2027-01","expected_rate":"0.03","published_on":"2027-01-05"}]}`,
		`{"contracts":[],"wakala_months":[{"month":"2027-01","expected_rate":"0.03","published_on":"2026-12-05"},` +
			`{"month":"2027-01","expected_rate":"0.03","published_on":"2026-12-05"}]}`,
		`{"contracts":[],"rates":[]}`,
	} {
		if _, err := product.LoadBook(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestMurabahaRebateAndPerforming(t *testing.T) {
	m := product.MurabahaV1()
	c := product.Contract{ID: uuid.New(), Product: product.MurabahaCode, CustomerID: uuid.New(), Currency: "AED",
		Murabaha: &product.MurabahaTerms{CustomerAccountID: uuid.New(), CostMinor: 1_200_000, ProfitMinor: 60_000,
			Instalments: 6, FirstDue: "2027-01-31"}}
	sched, err := m.Schedule(c)
	if err != nil {
		t.Fatal(err)
	}
	half, _ := money.NewRate(1, 2)
	all, _ := money.NewRate(1, 1)
	for _, tc := range []struct {
		month, day       int
		share            money.Rate
		unearned, rebate int64
	}{
		{3, 15, half, 28_836, 14_418},         // instalments 3-6 unearned
		{1, 31, all, 60_000 - 16_945, 43_055}, // on a due date, that instalment is earned
		{6, 30, all, 0, 0},                    // nothing left
		{1, 1, half, 60_000, 30_000},          // before the first due date
		{2, 27, half, 43_055, 21_528},         // 21,527.5 -> 21,528 (half-even)
	} {
		u, r, err := m.Rebate(sched, product.Date(2027, 1, 1).AddDate(0, tc.month-1, tc.day-1), tc.share)
		if err != nil || u != tc.unearned || r != tc.rebate {
			t.Errorf("%d-%d: unearned %d rebate %d err %v; want %d, %d", tc.month, tc.day, u, r, err, tc.unearned, tc.rebate)
		}
	}

	npf := &product.Murabaha{GraceDays: 7, NonPerformingDays: 30}
	second := &sched.Instalments[1] // due 28 Feb
	if ok, _ := npf.Performing(second, product.Date(2027, 3, 30)); !ok {
		t.Error("30 days overdue is still performing")
	}
	ok, from := npf.Performing(second, product.Date(2027, 3, 31))
	if ok || !from.Equal(product.Date(2027, 3, 31)) {
		t.Errorf("31 days overdue: performing %v from %v", ok, from)
	}
	if ok, _ := npf.Performing(nil, product.Date(2030, 1, 1)); !ok {
		t.Error("nothing overdue is non-performing")
	}
	if ok, _ := (&product.Murabaha{}).Performing(second, product.Date(2030, 1, 1)); !ok {
		t.Error("NonPerformingDays 0 suspended profit")
	}
}

func TestValidateP9Terms(t *testing.T) {
	w := product.WakalaSavingsV1(&product.MemoryBook{})
	wc := product.Contract{ID: uuid.New(), Product: product.WakalaCode, CustomerID: uuid.New(), Currency: "AED"}
	if err := w.Validate(wc); err != nil {
		t.Fatal(err)
	}
	for name, terms := range map[string]*product.WakalaTerms{
		"close without account": {CloseOn: "2027-03-15"},
		"bad close date":        {CustomerAccountID: uuid.New(), CloseOn: "15/03/2027"},
	} {
		c := wc
		c.Wakala = terms
		if err := w.Validate(c); !errors.Is(err, product.ErrInvalidContract) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	if err := (&product.Wakala{}).Validate(wc); !errors.Is(err, product.ErrRates) {
		t.Errorf("no rate source: err %v", err)
	}

	m := product.MurabahaV1()
	mc := product.Contract{ID: uuid.New(), Product: product.MurabahaCode, CustomerID: uuid.New(), Currency: "AED",
		Murabaha: &product.MurabahaTerms{CustomerAccountID: uuid.New(), CostMinor: 100_000, ProfitMinor: 5_000,
			Instalments: 12, FirstDue: "2027-01-31", SettleOn: "2027-06-15", SettlementRebate: "0.5"}}
	if err := m.Validate(mc); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*product.MurabahaTerms){
		"rebate above 1":         func(t *product.MurabahaTerms) { t.SettlementRebate = "1.5" },
		"rebate as a percentage": func(t *product.MurabahaTerms) { t.SettlementRebate = "50%" },
		"rebate without date":    func(t *product.MurabahaTerms) { t.SettleOn = "" },
		"bad settle date":        func(t *product.MurabahaTerms) { t.SettleOn = "June" },
	} {
		terms := *mc.Murabaha
		mut(&terms)
		c := mc
		c.Murabaha = &terms
		if err := m.Validate(c); !errors.Is(err, product.ErrInvalidContract) {
			t.Errorf("%s: err %v", name, err)
		}
	}
}
