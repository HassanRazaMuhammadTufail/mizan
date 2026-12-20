package money

import (
	"errors"
	"math"
	"math/big"
	"math/rand"
	"testing"
	"time"
)

func date(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func mustRate(t testing.TB, s string) Rate {
	t.Helper()
	r, err := ParseRate(s)
	if err != nil {
		t.Fatalf("ParseRate(%q): %v", s, err)
	}
	return r
}

func aed(minor int64) Amount { return Amount{minor, "AED"} }

func TestExponentTable(t *testing.T) {
	for c, want := range map[Currency]int{"AED": 2, "USD": 2, "KWD": 3, "BHD": 3, "JPY": 0} {
		got, err := Exponent(c)
		if err != nil || got != want {
			t.Errorf("Exponent(%s) = %d, %v; want %d", c, got, err, want)
		}
	}
	if _, err := Exponent("XXX"); !errors.Is(err, ErrUnknownCurrency) {
		t.Errorf("unknown currency: %v", err)
	}
}

func TestParseAndStringAmount(t *testing.T) {
	tests := []struct {
		in   string
		cur  Currency
		want int64
		str  string
		err  error
	}{
		{"10000.00", "AED", 1000000, "10000.00 AED", nil},
		{"10000", "AED", 1000000, "10000.00 AED", nil},
		{"0.5", "AED", 50, "0.50 AED", nil},
		{"-0.05", "AED", -5, "-0.05 AED", nil},
		{"1.234", "KWD", 1234, "1.234 KWD", nil},
		{"500", "JPY", 500, "500 JPY", nil},
		{"1.001", "AED", 0, "", ErrInvalidAmount}, // no silent rounding of input
		{"1.", "AED", 0, "", ErrInvalidAmount},
		{".5", "AED", 0, "", ErrInvalidAmount},
		{"1,000.00", "AED", 0, "", ErrInvalidAmount},
		{"1e3", "AED", 0, "", ErrInvalidAmount},
		{"", "AED", 0, "", ErrInvalidAmount},
		{"92233720368547758.07", "AED", math.MaxInt64, "92233720368547758.07 AED", nil},
		{"92233720368547758.08", "AED", 0, "", ErrOverflow},
		{"1", "XXX", 0, "", ErrUnknownCurrency},
	}
	for _, tc := range tests {
		got, err := ParseAmount(tc.in, tc.cur)
		if !errors.Is(err, tc.err) {
			t.Errorf("ParseAmount(%q): err %v, want %v", tc.in, err, tc.err)
			continue
		}
		if err == nil && (got.Minor != tc.want || got.String() != tc.str) {
			t.Errorf("ParseAmount(%q) = %d %q; want %d %q", tc.in, got.Minor, got.String(), tc.want, tc.str)
		}
	}
	if s := (Amount{math.MinInt64, "AED"}).String(); s != "-92233720368547758.08 AED" {
		t.Errorf("MinInt64 string = %q", s)
	}
}

func TestParseRate(t *testing.T) {
	good := map[string]string{"0.0325": "0.0325", "0": "0", "1": "1", "0.050": "0.05", "00.1": "0.1", "1.000000000000": "1"}
	for in, want := range good {
		r, err := ParseRate(in)
		if err != nil || r.String() != want {
			t.Errorf("ParseRate(%q) = %q, %v; want %q", in, r.String(), err, want)
		}
	}
	for _, in := range []string{"", "-0.1", "+0.1", "3.25%", "1e-2", "0.1234567890123", ".5", "5.", "abc", "1/3", " 0.1", "12345.0"} {
		if _, err := ParseRate(in); !errors.Is(err, ErrInvalidRate) {
			t.Errorf("ParseRate(%q) err = %v, want ErrInvalidRate", in, err)
		}
	}
	if _, err := ParseRate("1.01"); !errors.Is(err, ErrRateRange) {
		t.Errorf("1.01: %v", err)
	}
	if _, err := Accrue(aed(1), Rate{}, date(2025, 1, 1), date(2025, 1, 2), Actual365Fixed); !errors.Is(err, ErrInvalidRate) {
		t.Errorf("zero Rate: %v", err)
	}
}

func TestDayCount(t *testing.T) {
	tests := []struct {
		name       string
		start, end time.Time
		want       int64
	}{
		// Start inclusive, end exclusive: 1 Jan..1 Feb is 31 days.
		{"january", date(2025, 1, 1), date(2025, 2, 1), 31},
		{"same day", date(2025, 3, 5), date(2025, 3, 5), 0},
		{"one day", date(2025, 3, 5), date(2025, 3, 6), 1},
		{"non-leap year", date(2023, 1, 1), date(2024, 1, 1), 365},
		{"leap year", date(2024, 1, 1), date(2025, 1, 1), 366},
		{"feb leap", date(2024, 2, 1), date(2024, 3, 1), 29},
		{"feb non-leap", date(2025, 2, 1), date(2025, 3, 1), 28},
		{"across 29 feb", date(2024, 2, 28), date(2024, 3, 1), 2},
		{"2100 not leap", date(2100, 2, 1), date(2100, 3, 1), 28},
		{"2000 leap", date(2000, 2, 1), date(2000, 3, 1), 29},
	}
	for _, tc := range tests {
		for _, c := range []Convention{Actual365Fixed, Actual360} {
			got, err := DayCount(c, tc.start, tc.end)
			if err != nil || got != tc.want {
				t.Errorf("%s %v: got %d, %v; want %d", tc.name, c, got, err, tc.want)
			}
		}
	}
	// Time of day and zone are ignored: only the calendar date counts.
	dubai := time.FixedZone("GST", 4*3600)
	a := time.Date(2025, 1, 1, 23, 59, 0, 0, dubai)
	b := time.Date(2025, 1, 2, 0, 1, 0, 0, dubai)
	if n, _ := DayCount(Actual365Fixed, a, b); n != 1 {
		t.Errorf("date-only count = %d, want 1", n)
	}
	if _, err := DayCount(Actual365Fixed, date(2025, 1, 2), date(2025, 1, 1)); !errors.Is(err, ErrInvalidPeriod) {
		t.Errorf("reversed: %v", err)
	}
	if _, err := DayCount(0, date(2025, 1, 1), date(2025, 1, 2)); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("bad convention: %v", err)
	}
}

func TestAccrueHandWorked(t *testing.T) {
	// principal AED 10,000.00 = 1,000,000 fils; rate 0.0325.
	// 1,000,000 * 0.0325 = 32,500 fils per year.
	tests := []struct {
		name       string
		start, end time.Time
		conv       Convention
		exact      string // exact accrual in fils, 9 dp
		half       int64  // half-even posting in fils
	}{
		// 31 days A/365: 32,500*31/365 = 1,007,500/365 = 2760.273972603 fils
		// = AED 27.6027... -> 27.60
		{"31d A/365", date(2025, 1, 1), date(2025, 2, 1), Actual365Fixed, "2760.273972603", 2760},
		// full non-leap year: exactly 32,500 fils = AED 325.00
		{"365d A/365", date(2023, 1, 1), date(2024, 1, 1), Actual365Fixed, "32500.000000000", 32500},
		// leap year 366 days: 32,500*366/365 = 32,589.041095890 -> 32,589
		{"366d A/365 leap", date(2024, 1, 1), date(2025, 1, 1), Actual365Fixed, "32589.041095890", 32589},
		// Feb 2024 29 days: 32,500*29/365 = 2582.191780822 -> 2582
		{"29d leap Feb", date(2024, 2, 1), date(2024, 3, 1), Actual365Fixed, "2582.191780822", 2582},
		// 31 days A/360: 1,007,500/360 = 2798.611111111 -> 2799
		{"31d A/360", date(2025, 1, 1), date(2025, 2, 1), Actual360, "2798.611111111", 2799},
		{"zero days", date(2025, 1, 1), date(2025, 1, 1), Actual365Fixed, "0.000000000", 0},
	}
	for _, tc := range tests {
		a, err := Accrue(aed(1000000), mustRate(t, "0.0325"), tc.start, tc.end, tc.conv)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := a.Rat().FloatString(9); got != tc.exact {
			t.Errorf("%s: exact %s, want %s", tc.name, got, tc.exact)
		}
		r, err := a.Round(HalfEven)
		if err != nil || r.Minor != tc.half {
			t.Errorf("%s: rounded %v, %v; want %d", tc.name, r, err, tc.half)
		}
	}
	if _, err := Accrue(aed(-1), mustRate(t, "0.01"), date(2025, 1, 1), date(2025, 1, 2), Actual365Fixed); !errors.Is(err, ErrInvalidAmount) {
		t.Errorf("negative principal: %v", err)
	}
}

func TestAccrueAdditiveAcrossBoundary(t *testing.T) {
	// [a,b) + [b,c) == [a,c) exactly: no day counted twice or dropped.
	r := mustRate(t, "0.0425")
	p := aed(123456789)
	a, b, c := date(2024, 2, 10), date(2024, 3, 1), date(2024, 5, 17)
	x, _ := Accrue(p, r, a, b, Actual365Fixed)
	y, _ := Accrue(p, r, b, c, Actual365Fixed)
	z, _ := Accrue(p, r, a, c, Actual365Fixed)
	s, _ := x.Add(y)
	if s.Rat().Cmp(z.Rat()) != 0 {
		t.Errorf("not additive: %s + %s != %s", x, y, z)
	}
}

func TestRoundTables(t *testing.T) {
	// x, half-even, half-up (ties away from zero), down, up
	tests := []struct {
		x                      string
		even, halfUp, down, up int64
	}{
		{"0", 0, 0, 0, 0},
		{"0.4", 0, 0, 0, 1},
		{"0.5", 0, 1, 0, 1},
		{"0.6", 1, 1, 0, 1},
		{"1.5", 2, 2, 1, 2},
		{"2.5", 2, 3, 2, 3},
		{"3.5", 4, 4, 3, 4},
		{"2.4999999999", 2, 2, 2, 3},
		{"2.5000000001", 3, 3, 2, 3},
		{"-0.5", 0, -1, 0, -1},
		{"-1.5", -2, -2, -1, -2},
		{"-2.5", -2, -3, -2, -3},
		{"-2.6", -3, -3, -2, -3},
	}
	for _, tc := range tests {
		x, ok := new(big.Rat).SetString(tc.x)
		if !ok {
			t.Fatal(tc.x)
		}
		for mode, want := range map[RoundingMode]int64{HalfEven: tc.even, HalfUp: tc.halfUp, Down: tc.down, Up: tc.up} {
			got, err := Round(x, mode)
			if err != nil || got != want {
				t.Errorf("Round(%s, %v) = %d, %v; want %d", tc.x, mode, got, err, want)
			}
		}
	}
	if _, err := Round(new(big.Rat), 99); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("bad mode: %v", err)
	}
	if _, err := Round(nil, HalfEven); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("nil: %v", err)
	}
}

func TestOverflowIsAnError(t *testing.T) {
	hiAmt, loAmt := aed(math.MaxInt64), aed(math.MinInt64)
	if _, err := hiAmt.Add(aed(1)); !errors.Is(err, ErrOverflow) {
		t.Errorf("add: %v", err)
	}
	if _, err := loAmt.Add(aed(-1)); !errors.Is(err, ErrOverflow) {
		t.Errorf("add neg: %v", err)
	}
	if _, err := loAmt.Sub(aed(1)); !errors.Is(err, ErrOverflow) {
		t.Errorf("sub: %v", err)
	}
	if _, err := hiAmt.Sub(aed(-1)); !errors.Is(err, ErrOverflow) {
		t.Errorf("sub neg: %v", err)
	}
	if _, err := loAmt.Neg(); !errors.Is(err, ErrOverflow) {
		t.Errorf("neg: %v", err)
	}
	if _, err := aed(math.MaxInt64/2 + 1).MulInt(2); !errors.Is(err, ErrOverflow) {
		t.Errorf("mul: %v", err)
	}
	if _, err := aed(math.MinInt64).MulInt(-1); !errors.Is(err, ErrOverflow) {
		t.Errorf("mul minint: %v", err)
	}
	if _, err := aed(-1).MulInt(math.MinInt64); !errors.Is(err, ErrOverflow) {
		t.Errorf("mul minint b: %v", err)
	}
	if got, err := aed(3).MulInt(-4); err != nil || got.Minor != -12 {
		t.Errorf("mul ok: %v %v", got, err)
	}
	if _, err := aed(1).Add(Amount{1, "USD"}); !errors.Is(err, ErrCurrencyMismatch) {
		t.Errorf("mismatch: %v", err)
	}
	huge := new(big.Rat).SetInt(new(big.Int).Lsh(big.NewInt(1), 70))
	if _, err := Round(huge, HalfEven); !errors.Is(err, ErrOverflow) {
		t.Errorf("round huge: %v", err)
	}
	if _, err := Allocate(1, 0); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("alloc 0 parts: %v", err)
	}
	// A ledger that would overflow errors and stays unchanged.
	l, _ := NewAccrualLedger("AED", HalfEven)
	if _, err := l.Add(Accrual{huge, "AED"}); !errors.Is(err, ErrOverflow) {
		t.Errorf("ledger: %v", err)
	}
	if l.Posted().Minor != 0 || l.Carry().Sign() != 0 {
		t.Error("ledger changed after error")
	}
}

func TestAmountCmp(t *testing.T) {
	if c, _ := aed(1).Cmp(aed(2)); c != -1 {
		t.Error("cmp")
	}
	if c, _ := aed(2).Cmp(aed(2)); c != 0 {
		t.Error("cmp")
	}
	if c, _ := aed(3).Cmp(aed(2)); c != 1 {
		t.Error("cmp")
	}
	if _, err := aed(3).Cmp(Amount{2, "USD"}); err == nil {
		t.Error("cmp mismatch")
	}
	if _, err := NewAmount(1, "ZZZ"); err == nil {
		t.Error("NewAmount unknown")
	}
}

func TestLedgerCarriesRemainder(t *testing.T) {
	// Hand-worked: AED 1,000.00 (100,000 fils) at 0.0365 A/365: exactly
	// 100,000*0.0365/365 = 10 fils/day... use 0.0330 instead for a fraction:
	// 100,000 * 0.033 / 365 = 9.041095890 fils/day. 10 days = 90.41095890.
	// Half-even daily postings: cumulative 9.04->9, 18.08->18, 27.12->27,
	// 36.16->36, 45.21->45, 54.25->54, 63.29->63, 72.33->72, 81.37->81,
	// 90.41->90; every posting 9 and the total is 90 = round(90.41).
	ps, err := DailyPostings(aed(100000), mustRate(t, "0.033"), date(2025, 6, 1), date(2025, 6, 11), Actual365Fixed, HalfEven)
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for i, p := range ps {
		if p.Amount.Minor != 9 {
			t.Errorf("day %d posting %d, want 9", i, p.Amount.Minor)
		}
		sum += p.Amount.Minor
	}
	if sum != 90 || len(ps) != 10 {
		t.Errorf("sum %d over %d days; want 90 over 10", sum, len(ps))
	}
	// A case where the remainder surfaces: 100,000 fils at 0.0400/365 =
	// 10.958904109 fils/day. Cumulative: 10.96->11, 21.92->22, 32.88->33,
	// 43.84->44, 54.79->55, 65.75->66, 76.71->77, 87.67->88, 98.63->99,
	// 109.59->110. Postings 11,11,11,11,11,11,11,11,11,11 sum 110.
	// 100,000 at 0.0366/365 = 10.027397 fils/day: 10.03->10, 20.05->20,
	// 30.08->30, 40.11->40, 50.14->50, 60.16->60, 70.19->70, 80.22->80,
	// 90.25->90, 100.27->100; plus day 11 raises to 110.30 -> 110.
	ps, _ = DailyPostings(aed(100000), mustRate(t, "0.0366"), date(2025, 6, 1), date(2025, 6, 12), Actual365Fixed, HalfEven)
	var total int64
	for _, p := range ps {
		total += p.Amount.Minor
	}
	if total != 110 {
		t.Errorf("total %d, want 110", total)
	}
}

func TestPropertyDailyPostingsEqualPeriodRoundedOnce(t *testing.T) {
	rng := rand.New(rand.NewSource(20250101)) //nolint:gosec // seeded, deterministic test data
	convs := []Convention{Actual365Fixed, Actual360}
	modes := []RoundingMode{HalfEven, HalfUp, Down, Up}
	for i := 0; i < 1000; i++ {
		p := aed(rng.Int63n(2_000_000_000_000)) // up to AED 20bn
		rate := mustRate(t, new(big.Rat).SetFrac64(rng.Int63n(1_000_001), 1_000_000).FloatString(6))
		start := date(2020, 1, 1).AddDate(0, 0, rng.Intn(3000))
		end := start.AddDate(0, 0, rng.Intn(800))
		conv, mode := convs[rng.Intn(2)], modes[rng.Intn(len(modes))]

		ps, err := DailyPostings(p, rate, start, end, conv, mode)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for _, d := range ps {
			if d.Amount.Minor < 0 {
				t.Fatalf("negative daily posting %v", d)
			}
			sum += d.Amount.Minor
		}
		whole, _ := Accrue(p, rate, start, end, conv)
		want, err := whole.Round(mode)
		if err != nil {
			t.Fatal(err)
		}
		if sum != want.Minor {
			t.Fatalf("p=%v rate=%s %s..%s %v %v: sum of daily %d != period rounded once %d",
				p, rate, start.Format("2006-01-02"), end.Format("2006-01-02"), conv, mode, sum, want.Minor)
		}
	}
}

func TestPropertyLedgerVariablePrincipal(t *testing.T) {
	// Balances change daily (a savings account). The ledger sum must still
	// be the exact cumulative accrual rounded once, and the carry is
	// bounded by one unit.
	rng := rand.New(rand.NewSource(7)) //nolint:gosec // seeded, deterministic test data
	for i := 0; i < 500; i++ {
		l, _ := NewAccrualLedger("AED", HalfEven)
		exact := new(big.Rat)
		rate := mustRate(t, "0.0325")
		day := date(2024, 1, 1)
		var sum int64
		for d := 0; d < 1+rng.Intn(400); d++ {
			a, _ := Accrue(aed(rng.Int63n(50_000_000_00)), rate, day, day.AddDate(0, 0, 1), Actual365Fixed)
			day = day.AddDate(0, 0, 1)
			exact.Add(exact, a.Rat())
			p, err := l.Add(a)
			if err != nil || p.Minor < 0 {
				t.Fatalf("add: %v %v", p, err)
			}
			sum += p.Minor
			if c := l.Carry(); new(big.Rat).Abs(c).Cmp(big.NewRat(1, 2)) > 0 {
				t.Fatalf("carry %s exceeds half a fil", c.FloatString(6))
			}
		}
		want, _ := Round(exact, HalfEven)
		if sum != want || l.Posted().Minor != want {
			t.Fatalf("sum %d posted %d want %d", sum, l.Posted().Minor, want)
		}
	}
}

func TestLedgerRejects(t *testing.T) {
	if _, err := NewAccrualLedger("ZZZ", HalfEven); err == nil {
		t.Error("unknown currency")
	}
	if _, err := NewAccrualLedger("AED", 0); err == nil {
		t.Error("bad mode")
	}
	l, _ := NewAccrualLedger("AED", HalfEven)
	if _, err := l.Add(Accrual{big.NewRat(-1, 2), "AED"}); err == nil {
		t.Error("negative accrual")
	}
	if _, err := l.Add(Accrual{big.NewRat(1, 2), "USD"}); !errors.Is(err, ErrCurrencyMismatch) {
		t.Error("currency")
	}
	if _, err := DailyPostings(aed(1), mustRate(t, "0.1"), date(1900, 1, 1), date(2100, 1, 1), Actual365Fixed, HalfEven); !errors.Is(err, ErrInvalidPeriod) {
		t.Errorf("too long: %v", err)
	}
}

func sum64(xs []int64) int64 {
	var s int64
	for _, x := range xs {
		s += x
	}
	return s
}

func TestAllocateHandWorked(t *testing.T) {
	tests := []struct {
		total int64
		n     int
		want  []int64
	}{
		{100, 3, []int64{34, 33, 33}}, // 33.33.. each; one leftover goes to the first
		{100, 4, []int64{25, 25, 25, 25}},
		{1, 3, []int64{1, 0, 0}},
		{0, 3, []int64{0, 0, 0}},
		{-100, 3, []int64{-34, -33, -33}},
		{10, 1, []int64{10}},
		{math.MinInt64, 2, []int64{math.MinInt64 / 2, math.MinInt64 / 2}},
	}
	for _, tc := range tests {
		got, err := Allocate(tc.total, tc.n)
		if err != nil {
			t.Fatal(err)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Errorf("Allocate(%d,%d) = %v, want %v", tc.total, tc.n, got, tc.want)
				break
			}
		}
	}
	// 100 by weights 1:2 -> 33.33 / 66.67 -> floors 33, 66, leftover to the
	// larger remainder (2/3) -> 33, 67.
	got, _ := AllocateWeighted(100, []int64{1, 2})
	if got[0] != 33 || got[1] != 67 {
		t.Errorf("weighted = %v", got)
	}
	got, _ = AllocateWeighted(10, []int64{0, 1, 0, 1})
	if got[0] != 0 || got[2] != 0 || got[1]+got[3] != 10 {
		t.Errorf("zero weights = %v", got)
	}
	if _, err := AllocateWeighted(1, []int64{0, 0}); err == nil {
		t.Error("zero sum")
	}
	if _, err := AllocateWeighted(1, []int64{-1, 2}); err == nil {
		t.Error("negative weight")
	}
	if _, err := AllocateWeighted(1, nil); err == nil {
		t.Error("no weights")
	}
}

func TestPropertyAllocation(t *testing.T) {
	rng := rand.New(rand.NewSource(99)) //nolint:gosec // seeded, deterministic test data
	for i := 0; i < 20000; i++ {
		total := rng.Int63() >> uint(rng.Intn(60))
		if rng.Intn(2) == 0 {
			total = -total
		}
		n := 1 + rng.Intn(60)
		parts, err := Allocate(total, n)
		if err != nil {
			t.Fatal(err)
		}
		if len(parts) != n || sum64(parts) != total {
			t.Fatalf("Allocate(%d,%d) sums to %d", total, n, sum64(parts))
		}
		lo, hi := parts[0], parts[0]
		for _, p := range parts {
			if (total >= 0 && p < 0) || (total <= 0 && p > 0) {
				t.Fatalf("part %d has wrong sign for total %d", p, total)
			}
			lo, hi = min(lo, p), max(hi, p)
		}
		if hi-lo > 1 {
			t.Fatalf("parts differ by more than one: %v", parts)
		}
		// weighted
		w := make([]int64, n)
		var anyPos bool
		for j := range w {
			if rng.Intn(4) != 0 {
				w[j] = rng.Int63n(1000)
			}
			anyPos = anyPos || w[j] > 0
		}
		if !anyPos {
			w[0] = 1
		}
		wp, err := AllocateWeighted(total, w)
		if err != nil || sum64(wp) != total {
			t.Fatalf("weighted(%d,%v) = %v, %v", total, w, wp, err)
		}
		for j, p := range wp {
			if (total >= 0 && p < 0) || (total <= 0 && p > 0) || (w[j] == 0 && p != 0) {
				t.Fatalf("weighted part %d=%d bad (w=%d total=%d)", j, p, w[j], total)
			}
		}
	}
}

func TestDueDates(t *testing.T) {
	got := DueDates(date(2025, 1, 31), 5)
	want := []time.Time{date(2025, 1, 31), date(2025, 2, 28), date(2025, 3, 31), date(2025, 4, 30), date(2025, 5, 31)}
	for i := range want {
		if !got[i].Equal(want[i]) {
			t.Errorf("due %d = %s, want %s", i, got[i], want[i])
		}
	}
	if d := DueDates(date(2024, 1, 31), 2)[1]; !d.Equal(date(2024, 2, 29)) {
		t.Errorf("leap Feb due = %s", d)
	}
	if d := DueDates(date(2025, 11, 15), 3)[2]; !d.Equal(date(2026, 1, 15)) {
		t.Errorf("year roll = %s", d)
	}
}

func checkSchedule(t *testing.T, s Schedule, cost, profit int64, n int) {
	t.Helper()
	if len(s.Instalments) != n {
		t.Fatalf("len %d want %d", len(s.Instalments), n)
	}
	var c, p, tot int64
	for i, in := range s.Instalments {
		if in.Number != i+1 || in.Cost.Minor < 0 || in.Profit.Minor < 0 ||
			in.Total.Minor != in.Cost.Minor+in.Profit.Minor {
			t.Fatalf("bad instalment %+v", in)
		}
		c, p, tot = c+in.Cost.Minor, p+in.Profit.Minor, tot+in.Total.Minor
	}
	if c != cost || p != profit || tot != cost+profit {
		t.Fatalf("columns sum cost=%d profit=%d total=%d; want %d %d %d", c, p, tot, cost, profit, cost+profit)
	}
}

func TestFlatScheduleHandWorked(t *testing.T) {
	// Cost AED 10,000.00 (1,000,000 fils), profit AED 600.00 (60,000), 12
	// instalments. Total 1,060,000 / 12 = 88,333.33 -> 88,333 x 11 =
	// 971,663; last = 1,060,000 - 971,663 = 88,337 (carries +4 fils).
	// Profit 60,000/12 = 5,000 exactly; cost part 83,333 x 11 and
	// 83,337 on the last.
	s, err := FlatSchedule(aed(1000000), aed(60000), 12, date(2025, 2, 1))
	if err != nil {
		t.Fatal(err)
	}
	checkSchedule(t, s, 1000000, 60000, 12)
	for i, in := range s.Instalments[:11] {
		if in.Total.Minor != 88333 || in.Profit.Minor != 5000 || in.Cost.Minor != 83333 {
			t.Errorf("instalment %d = %+v", i+1, in)
		}
	}
	if l := s.Instalments[11]; l.Total.Minor != 88337 || l.Cost.Minor != 83337 || l.Profit.Minor != 5000 {
		t.Errorf("last = %+v", l)
	}
	if s.Instalments[1].Due != date(2025, 3, 1) || s.PeriodicRate != nil {
		t.Errorf("due/rate: %v %v", s.Instalments[1].Due, s.PeriodicRate)
	}
}

func TestEffectiveRateScheduleHandWorked(t *testing.T) {
	// Cost 1,000 fils, profit 100, 2 instalments of 550. Solve
	// 550/(1+i) + 550/(1+i)^2 = 1000: with x = 1/(1+i),
	// 550x^2 + 550x - 1000 = 0, x = 0.93818.., i = 0.06590.
	// Period 1 profit = round(1000 * 0.0659) = 66; period 2 releases the
	// remaining 34 (check: opening balance 1000-(550-66) = 516; 516*0.0659
	// = 34.0).
	s, err := EffectiveRateSchedule(aed(1000), aed(100), 2, date(2025, 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	checkSchedule(t, s, 1000, 100, 2)
	if s.Instalments[0].Profit.Minor != 66 || s.Instalments[1].Profit.Minor != 34 {
		t.Errorf("profits = %d, %d; want 66, 34", s.Instalments[0].Profit.Minor, s.Instalments[1].Profit.Minor)
	}
	if f, _ := s.PeriodicRate.Float64(); math.Abs(f-0.0659) > 0.0001 {
		t.Errorf("rate = %v", f)
	}
	// Zero profit: zero rate, no profit anywhere.
	z, err := EffectiveRateSchedule(aed(1000), aed(0), 4, date(2025, 1, 1))
	if err != nil || z.PeriodicRate.Sign() != 0 {
		t.Fatalf("zero profit: %v %v", z, err)
	}
	checkSchedule(t, z, 1000, 0, 4)
}

func TestPropertySchedules(t *testing.T) {
	rng := rand.New(rand.NewSource(2024)) //nolint:gosec // seeded, deterministic test data
	for i := 0; i < 1500; i++ {
		cost := 1 + rng.Int63n(5_000_000_00)
		profit := rng.Int63n(cost/2 + 1)
		n := 1 + rng.Intn(84)
		flat, err := FlatSchedule(aed(cost), aed(profit), n, date(2025, 1, 31))
		if err != nil {
			t.Fatalf("flat %d %d %d: %v", cost, profit, n, err)
		}
		checkSchedule(t, flat, cost, profit, n)
		eff, err := EffectiveRateSchedule(aed(cost), aed(profit), n, date(2025, 1, 31))
		if err != nil {
			t.Fatalf("effective %d %d %d: %v", cost, profit, n, err)
		}
		checkSchedule(t, eff, cost, profit, n)
		// Totals identical across methods; effective front-loads profit.
		for k := range eff.Instalments {
			if eff.Instalments[k].Total != flat.Instalments[k].Total {
				t.Fatalf("totals differ at %d", k)
			}
		}
		if n >= 3 && profit > int64(10*n) {
			if eff.Instalments[0].Profit.Minor < eff.Instalments[n-1].Profit.Minor {
				t.Fatalf("profit not front-loaded: %d %d %d", cost, profit, n)
			}
		}
	}
}

func TestScheduleRejects(t *testing.T) {
	d := date(2025, 1, 1)
	bad := []struct {
		c, p Amount
		n    int
	}{
		{aed(0), aed(1), 3}, {aed(-5), aed(1), 3}, {aed(5), aed(-1), 3},
		{aed(5), aed(1), 0}, {aed(5), aed(1), maxInstalments + 1},
		{aed(5), Amount{1, "USD"}, 3}, {Amount{5, "ZZZ"}, Amount{1, "ZZZ"}, 3},
		{aed(math.MaxInt64), aed(1), 3},
	}
	for _, b := range bad {
		if _, err := FlatSchedule(b.c, b.p, b.n, d); err == nil {
			t.Errorf("flat accepted %+v", b)
		}
		if _, err := EffectiveRateSchedule(b.c, b.p, b.n, d); err == nil {
			t.Errorf("effective accepted %+v", b)
		}
	}
	// Tiny total over many instalments never yields a negative part.
	s, err := FlatSchedule(aed(6), aed(0), 10, d)
	if err != nil {
		t.Fatal(err)
	}
	checkSchedule(t, s, 6, 0, 10)
}

func FuzzParseRate(f *testing.F) {
	for _, s := range []string{"0.0325", "0", "1", "", "-1", "1e5", "0.1234567890123", "99999", "0.", ".5", "١٢"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		r, err := ParseRate(s)
		if err != nil {
			if !errors.Is(err, ErrInvalidRate) && !errors.Is(err, ErrRateRange) {
				t.Fatalf("untyped error %v", err)
			}
			return
		}
		if r.Rat().Sign() < 0 || r.Rat().Cmp(big.NewRat(1, 1)) > 0 {
			t.Fatalf("out of range: %s", r)
		}
		r2, err := ParseRate(r.String())
		if err != nil || r2.Rat().Cmp(r.Rat()) != 0 {
			t.Fatalf("round trip %q -> %q: %v", s, r, err)
		}
	})
}

func FuzzParseAmount(f *testing.F) {
	for _, s := range []string{"10000.00", "-0.05", "0", "", "1.001", "92233720368547758.08", "+1", "-", ".", "1,0", "9999999999999999999999"} {
		f.Add(s, "AED")
	}
	f.Add("1.234", "KWD")
	f.Add("5", "JPY")
	f.Fuzz(func(t *testing.T, s, cur string) {
		a, err := ParseAmount(s, Currency(cur))
		if err != nil {
			return
		}
		str := a.String()
		back, err := ParseAmount(str[:len(str)-len(cur)-1], Currency(cur))
		if err != nil || back != a {
			t.Fatalf("round trip %q -> %q -> %v, %v", s, str, back, err)
		}
	})
}
