package screening

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func newTestScreener(t testing.TB) *Screener {
	t.Helper()
	s, err := NewScreener(loadFixtures(t), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func top(t *testing.T, s *Screener, q Query) (Result, bool) {
	t.Helper()
	rs, err := s.Screen(q)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) == 0 {
		return Result{}, false
	}
	return rs[0], true
}

func TestExactAndExplanation(t *testing.T) {
	s := newTestScreener(t)
	r, ok := top(t, s, Query{Name: "Mohammed Tarvekh Belqadir"})
	if !ok || r.EntryID != "1001" || r.Band != BandStrong || r.Score != 1 {
		t.Fatalf("got %+v", r)
	}
	x := r.Explanation
	if x.MatchedName != "primary" || len(x.Tokens) != 3 || len(x.UnmatchedQuery) != 0 || x.DOB != "unknown" {
		t.Fatalf("explanation %+v", x)
	}
}

func TestReorderedMissingMiddleAndAliases(t *testing.T) {
	s := newTestScreener(t)
	for _, c := range []struct {
		name string
		id   string
		min  Band
	}{
		{"Belqadir Mohammed Tarvekh", "1001", BandStrong},
		{"Muhammad Belqadir", "1001", BandPotential},
		{"Abd al-Rahman Sulvani", "1002", BandStrong}, // good alias, exact
		{"M. Belqadir", "1001", BandPotential},        // low alias weighs less
	} {
		r, ok := top(t, s, Query{Name: c.name})
		if !ok || r.EntryID != c.id || r.Band < c.min {
			t.Errorf("%q: %+v", c.name, r)
		}
	}
	low, _ := top(t, s, Query{Name: "M. Belqadir"})
	if low.Band == BandStrong || low.Explanation.AliasWeight >= 1 || low.Explanation.MatchedName != "alias (low)" {
		t.Errorf("low alias should not be strong: %+v", low)
	}
}

func TestSecondaryFactors(t *testing.T) {
	s := newTestScreener(t)
	base, _ := top(t, s, Query{Name: "Mohammed Belqadir"})
	withDOB, _ := top(t, s, Query{Name: "Mohammed Belqadir", DateOfBirth: "1971-03-14", Nationality: "Norvania"})
	wrong, _ := top(t, s, Query{Name: "Mohammed Belqadir", DateOfBirth: "1950-01-01", Nationality: "Kestria"})
	if !(withDOB.Score > base.Score && wrong.Score < base.Score) {
		t.Fatalf("base %.3f good %.3f bad %.3f", base.Score, withDOB.Score, wrong.Score)
	}
	if withDOB.Explanation.DOB != "exact" || withDOB.Explanation.Nationality != "match" ||
		wrong.Explanation.DOB != "mismatch" || wrong.Explanation.Nationality != "mismatch" {
		t.Fatalf("explanations %+v %+v", withDOB.Explanation, wrong.Explanation)
	}
	y, _ := top(t, s, Query{Name: "Mohammed Belqadir", DateOfBirth: "1971"})
	if y.Explanation.DOB != "year" {
		t.Fatalf("year: %+v", y.Explanation)
	}
}

func TestSecondaryFactorsNeverCreateAMatch(t *testing.T) {
	s := newTestScreener(t)
	// Perfect DOB and nationality, unrelated name: no result at all.
	rs, err := s.Screen(Query{Name: "John Smith", DateOfBirth: "1971-03-14", Nationality: "Norvania"})
	if err != nil || len(rs) != 0 {
		t.Fatalf("got %v %v", rs, err)
	}
	// Weak name (common first name only) plus perfect secondary stays clear.
	rs, _ = s.Screen(Query{Name: "Mohammed Rashid Khan", DateOfBirth: "1971-03-14", Nationality: "Norvania"})
	for _, r := range rs {
		if r.Band != BandClear {
			t.Fatalf("secondary factors created a match: %+v", r)
		}
	}
	// A name below the gate ignores secondary factors entirely.
	rs, _ = s.Screen(Query{Name: "Mohammed Tarek Haddad", DateOfBirth: "1971-03-14"})
	for _, r := range rs {
		if r.Explanation.NameScore < s.cfg.SecondaryGate && r.Explanation.Adjustment != 0 {
			t.Fatalf("adjusted below gate: %+v", r)
		}
	}
}

func TestSingleTokenCap(t *testing.T) {
	s := newTestScreener(t)
	rs, _ := s.Screen(Query{Name: "Mohammed"})
	for _, r := range rs {
		if r.Band != BandClear || !r.Explanation.SingleTokenCapped {
			t.Fatalf("lone first name must stay clear: %+v", r)
		}
	}
}

func TestDeterministicOrder(t *testing.T) {
	s := newTestScreener(t)
	q := Query{Name: "Mohammed Hussein Ahmad Khalid", DateOfBirth: "1971"}
	first, _ := s.Screen(q)
	for i := 0; i < 20; i++ {
		again, _ := s.Screen(q)
		if !reflect.DeepEqual(first, again) {
			t.Fatal("non-deterministic output")
		}
	}
	// Equal scores order by id: duplicate entry with a higher id.
	es := loadFixtures(t)
	dup := es[0]
	dup.ID = "0999"
	s2, _ := NewScreener(append([]Entry{es[0], dup}, es[1:]...), DefaultConfig())
	rs, _ := s2.Screen(Query{Name: "Mohammed Tarvekh Belqadir"})
	if len(rs) < 2 || rs[0].EntryID != "0999" || rs[1].EntryID != "1001" {
		t.Fatalf("tie order: %+v", rs)
	}
}

func TestScreenErrorsDoNotLeakInput(t *testing.T) {
	s := newTestScreener(t)
	probe := "Zxqv-Leakcheck-Name"
	for _, q := range []Query{
		{Name: ""},
		{Name: "محمد"},
		{Name: probe, DateOfBirth: "bad-dob-" + probe},
		{Name: probe, Nationality: "محمد"},
		{Name: strings.Repeat(probe, 100)},
	} {
		_, err := s.Screen(q)
		if err == nil {
			t.Errorf("expected error for %+v", q.Name)
			continue
		}
		if strings.Contains(strings.ToLower(err.Error()), "leakcheck") || strings.Contains(err.Error(), "محمد") {
			t.Errorf("error leaks input: %v", err)
		}
	}
	if _, err := s.Screen(Query{Name: "x", DateOfBirth: "zz"}); !errors.Is(err, ErrInvalidDOB) {
		t.Errorf("want ErrInvalidDOB, got %v", err)
	}
}

func TestConfigValidate(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []func(*Config){
		func(c *Config) { c.Potential = 0.99 },
		func(c *Config) { c.Strong = 1.5 },
		func(c *Config) { c.TokenFloor = 0 },
		func(c *Config) { c.LowAliasWeight = 2 },
		func(c *Config) { c.MinReport = 0.95 },
		func(c *Config) { c.DOBMismatch = 0.1 },
		func(c *Config) { c.SingleTokenCap = 0 },
		func(c *Config) { c.SecondaryGate = 2 },
	}
	for i, f := range bad {
		c := DefaultConfig()
		f(&c)
		if _, err := NewScreener(nil, c); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}

func TestEmptyListIsClear(t *testing.T) {
	s, _ := NewScreener(nil, DefaultConfig())
	rs, err := s.Screen(Query{Name: "Anyone Atall"})
	if err != nil || len(rs) != 0 || s.Len() != 0 {
		t.Fatal(rs, err)
	}
}
