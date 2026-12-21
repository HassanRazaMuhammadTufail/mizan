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

// rates is a book publishing 3.25% for January and February 2027.
func rates(t *testing.T) *product.MemoryBook {
	t.Helper()
	b := &product.MemoryBook{}
	for _, m := range []product.WakalaMonth{
		{Month: "2027-01", ExpectedRate: "0.0325", PublishedOn: "2026-12-20"},
		{Month: "2027-02", ExpectedRate: "0.0325", PublishedOn: "2027-01-20"},
	} {
		if err := b.SetWakalaMonth(m); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func TestMonthAccrualsMatchHandWorkedExample(t *testing.T) {
	w := product.WakalaSavingsV1(rates(t))
	entries := []ledgerclient.Entry{{Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, Amount: 1_000_000, EffectiveDate: product.Date(2026, 12, 31)}}
	days, err := w.MonthAccruals(entries, "AED", product.Date(2027, 1, 1), product.Date(2027, 1, 31))
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, d := range days {
		if d.OpeningBalance != 1_000_000 {
			t.Fatalf("%v opening balance %d", d.Date, d.OpeningBalance)
		}
		sum += d.Amount.Minor
	}
	if len(days) != 31 || sum != 2760 {
		t.Fatalf("%d days, total %d; want 31 days, 2760 fils (AED 27.60)", len(days), sum)
	}
}

func TestMonthAccrualsBalanceChangesAndPartialMonth(t *testing.T) {
	w := product.WakalaSavingsV1(rates(t))
	credit, debit := ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, ledgerv1.EntrySide_ENTRY_SIDE_DEBIT
	entries := []ledgerclient.Entry{
		{Side: credit, Amount: 500_000, EffectiveDate: product.Date(2027, 2, 1)}, // earns from the 2nd
		{Side: debit, Amount: 200_000, EffectiveDate: product.Date(2027, 2, 10)},
	}
	days, err := w.MonthAccruals(entries, "AED", product.Date(2027, 2, 1), product.Date(2027, 2, 15))
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 15 || days[0].OpeningBalance != 0 || days[1].OpeningBalance != 500_000 || days[10].OpeningBalance != 300_000 {
		t.Fatalf("unexpected days: %+v", days)
	}
	// Exact: (500,000 x 9 + 300,000 x 5) x 0.0325 / 365 = 534.25 -> 534.
	var sum int64
	for _, d := range days {
		sum += d.Amount.Minor
	}
	if sum != 534 {
		t.Fatalf("total %d, want 534", sum)
	}
}

func TestMurabahaValidate(t *testing.T) {
	m := product.MurabahaV1()
	good := product.Contract{ID: uuid.New(), Product: product.MurabahaCode, CustomerID: uuid.New(), Currency: money.Currency("AED"),
		Murabaha: &product.MurabahaTerms{CustomerAccountID: uuid.New(), CostMinor: 100_000, ProfitMinor: 5_000, Instalments: 12, FirstDue: "2027-01-31"}}
	if err := m.Validate(good); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*product.MurabahaTerms){
		"no account":     func(t *product.MurabahaTerms) { t.CustomerAccountID = uuid.Nil },
		"zero cost":      func(t *product.MurabahaTerms) { t.CostMinor = 0 },
		"no instalments": func(t *product.MurabahaTerms) { t.Instalments = 0 },
		"bad date":       func(t *product.MurabahaTerms) { t.FirstDue = "31/01/2027" },
		"negative fee":   func(t *product.MurabahaTerms) { t.LateChargeMinor = -1 },
	} {
		terms := *good.Murabaha
		mut(&terms)
		c := good
		c.Murabaha = &terms
		if err := m.Validate(c); !errors.Is(err, product.ErrInvalidContract) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := product.WakalaSavingsV1(&product.MemoryBook{}).Validate(good); !errors.Is(err, product.ErrInvalidContract) {
		t.Errorf("Wakala accepted Murabaha terms: %v", err)
	}
}

func TestLoadBook(t *testing.T) {
	id := uuid.NewString()
	b, err := product.LoadBook(strings.NewReader(`[{"id":"` + id + `","product":"wakala_savings","customer_id":"` + uuid.NewString() + `","currency":"AED"}]`))
	if err != nil {
		t.Fatal(err)
	}
	cs, _ := b.Contracts(t.Context())
	if len(cs) != 1 || cs[0].ID.String() != id {
		t.Fatalf("contracts %+v", cs)
	}
	for _, bad := range []string{
		`[{"id":"` + id + `","product":"x","customer_id":"` + id + `","currency":"AED","extra":1}]`,
		`[{"id":"` + id + `"},{"id":"` + id + `"}]`,
		`{}`,
	} {
		if _, err := product.LoadBook(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
