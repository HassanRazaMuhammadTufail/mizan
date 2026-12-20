package synth

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
)

type bufCloser struct{ *bytes.Buffer }

func (bufCloser) Close() error { return nil }

func render(t testing.TB, ds *Dataset) map[string][]byte {
	t.Helper()
	files := map[string]*bytes.Buffer{}
	_, err := Write(ds, func(name string) (io.WriteCloser, error) {
		b := &bytes.Buffer{}
		files[name] = b
		return bufCloser{b}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for k, v := range files {
		out[k] = v.Bytes()
	}
	return out
}

func gen1(t testing.TB, seed uint64, n, days int) *Dataset {
	t.Helper()
	ds, err := Generate(Config{Seed: seed, Customers: n, Days: days})
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

func TestDeterministic(t *testing.T) {
	a, b := render(t, gen1(t, 7, 300, 30)), render(t, gen1(t, 7, 300, 30))
	c := render(t, gen1(t, 8, 300, 30))
	for name := range a {
		if !bytes.Equal(a[name], b[name]) {
			t.Errorf("%s differs for the same seed", name)
		}
	}
	if bytes.Equal(a[FileTransactions], c[FileTransactions]) || bytes.Equal(a[FileCustomers], c[FileCustomers]) {
		t.Error("different seed gave identical output")
	}
}

func TestTypologyPrevalence(t *testing.T) {
	ds := gen1(t, 1, 2000, 90)
	inst := map[string]map[string]bool{}
	for _, l := range ds.Labels {
		if inst[l.Typology] == nil {
			inst[l.Typology] = map[string]bool{}
		}
		inst[l.Typology][l.InstanceID] = true
	}
	p := DefaultPrevalence()
	want := map[string]int{
		Structuring: count(p.Structuring, 2000), Funnel: count(p.Funnel, 2000), Velocity: count(p.Velocity, 2000),
		Ring: count(p.Ring, 2000) / 4, Dormant: count(p.Dormant, 2000), HNBusiness: count(p.HNBusiness, 2000),
		HNEid: count(p.HNEid, 2000), HNNewLandlord: count(p.HNNewLandlord, 2000),
	}
	for _, typ := range Typologies {
		if got := len(inst[typ]); got != want[typ] {
			t.Errorf("%s: %d instances, want %d", typ, got, want[typ])
		}
	}
}

func TestHardNegativesAreNotSuspicious(t *testing.T) {
	ds := gen1(t, 2, 500, 60)
	hn := 0
	for _, l := range ds.Labels {
		if strings.HasPrefix(l.Typology, "hn_") {
			hn++
			if l.Suspicious {
				t.Fatalf("hard negative %s marked suspicious", l.ID)
			}
		} else if !l.Suspicious {
			t.Fatalf("typology %s marked not suspicious", l.Typology)
		}
	}
	if hn == 0 {
		t.Fatal("no hard negatives")
	}
}

func TestNoNegativeBalanceAndConsistency(t *testing.T) {
	ds := gen1(t, 3, 500, 60)
	bal := map[string]int64{}
	for _, a := range ds.Accounts {
		bal[a.ID] = a.OpeningBalanceMinor
	}
	last := ""
	for _, x := range ds.Transactions {
		if x.Timestamp < last {
			t.Fatal("transactions not in time order")
		}
		last = x.Timestamp
		if x.AmountMinor <= 0 {
			t.Fatalf("non-positive amount %s", x.ID)
		}
		if x.Direction == "in" {
			bal[x.AccountID] += x.AmountMinor
		} else {
			bal[x.AccountID] -= x.AmountMinor
		}
		if bal[x.AccountID] < 0 || bal[x.AccountID] != x.BalanceAfterMinor {
			t.Fatalf("balance wrong or negative at %s: %d vs %d", x.ID, bal[x.AccountID], x.BalanceAfterMinor)
		}
	}
}

func TestIBANsValid(t *testing.T) {
	ds := gen1(t, 4, 300, 30)
	check := func(s string) {
		if s == "" {
			return
		}
		v, err := iban.Parse(s)
		if err != nil {
			t.Fatalf("invalid IBAN %q: %v", s, err)
		}
		if b := v.BankCode(); b < "990" || b > "999" {
			t.Fatalf("IBAN %q not a fictional bank code", s)
		}
	}
	for _, a := range ds.Accounts {
		check(a.IBAN)
		if v, _ := iban.Parse(a.IBAN); v.BankCode() != iban.MizanBankCode {
			t.Fatalf("account IBAN %s not Mizan", a.IBAN)
		}
	}
	for _, p := range ds.Payees {
		check(p.IBAN)
	}
	for _, x := range ds.Transactions {
		check(x.CounterpartyIBAN)
	}
}

func TestLabelsReferenceExistingIDs(t *testing.T) {
	ds := gen1(t, 5, 400, 45)
	cust, tx := map[string]bool{}, map[string]string{}
	for _, c := range ds.Customers {
		cust[c.ID] = true
	}
	for _, x := range ds.Transactions {
		tx[x.ID] = x.CustomerID
	}
	ids := map[string]bool{}
	for _, l := range ds.Labels {
		if ids[l.ID] {
			t.Fatalf("duplicate label id %s", l.ID)
		}
		ids[l.ID] = true
		if !cust[l.CustomerID] {
			t.Fatalf("label %s: unknown customer", l.ID)
		}
		switch l.Entity {
		case "customer":
			if l.EntityID != l.CustomerID {
				t.Fatalf("label %s: entity id mismatch", l.ID)
			}
		case "transaction":
			if tx[l.EntityID] != l.CustomerID {
				t.Fatalf("label %s: unknown transaction or wrong customer", l.ID)
			}
		default:
			t.Fatalf("label %s: bad entity %q", l.ID, l.Entity)
		}
	}
	for _, p := range ds.Payees {
		if !cust[p.CustomerID] {
			t.Fatalf("payee %s: unknown customer", p.ID)
		}
	}
}

func TestNamesNotOnDenylistAndSyllableMade(t *testing.T) {
	ds := gen1(t, 6, 2000, 14)
	seen := map[string]int{}
	for _, c := range ds.Customers {
		if IsCommonRealName(c.FullName) {
			t.Fatalf("name %q on denylist", c.FullName)
		}
		seen[c.FullName]++
	}
	if len(seen) < 1900 {
		t.Errorf("only %d distinct names in 2000 customers", len(seen))
	}
	if !IsCommonRealName("John Smith") || !IsCommonRealName("MOHAMMED ALI") {
		t.Error("denylist check broken")
	}
}

func TestLimits(t *testing.T) {
	for _, c := range []Config{{Customers: 1, Days: 30}, {Customers: 100, Days: 1}, {Customers: MaxCustomers, Days: MaxDays}} {
		if _, err := Generate(c); err == nil {
			t.Errorf("config %+v accepted", c)
		}
	}
}

func TestStructuringJustBelowThreshold(t *testing.T) {
	ds := gen1(t, 9, 500, 60)
	n := 0
	lab := map[string]string{}
	for _, l := range ds.Labels {
		if l.Entity == "transaction" && l.Role == "structured_in" {
			lab[l.EntityID] = l.InstanceID
		}
	}
	for _, x := range ds.Transactions {
		if _, ok := lab[x.ID]; ok {
			n++
			if x.AmountMinor >= 1000000 || x.AmountMinor < 800000 {
				t.Fatalf("structured amount %d not just below AED 10,000", x.AmountMinor)
			}
		}
	}
	if n < 10 {
		t.Fatalf("only %d structured transactions", n)
	}
}

func BenchmarkGenerate2000x90(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if _, err := Generate(Config{Seed: uint64(i), Customers: 2000, Days: 90}); err != nil {
			b.Fatal(err)
		}
	}
}
