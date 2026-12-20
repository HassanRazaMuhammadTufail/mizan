package screening

import (
	"math"
	"testing"
)

func TestJaroWinklerReferencePairs(t *testing.T) {
	// Published reference values (Winkler 1990; Wikipedia, Jaro-Winkler).
	cases := []struct {
		a, b string
		want float64
	}{
		{"MARTHA", "MARHTA", 0.961},
		{"DWAYNE", "DUANE", 0.84},
		{"DIXON", "DICKSONX", 0.813},
		{"", "", 1},
		{"abc", "", 0},
		{"same", "same", 1},
		{"abc", "xyz", 0},
	}
	for _, c := range cases {
		got := JaroWinkler(c.a, c.b)
		if math.Abs(got-c.want) > 0.0015 {
			t.Errorf("JaroWinkler(%q,%q)=%.4f want %.3f", c.a, c.b, got, c.want)
		}
		if math.Abs(got-JaroWinkler(c.b, c.a)) > 1e-12 {
			t.Errorf("not symmetric for %q,%q", c.a, c.b)
		}
	}
	if j := Jaro("MARTHA", "MARHTA"); math.Abs(j-0.9444) > 0.0001 {
		t.Errorf("Jaro MARTHA=%.4f", j)
	}
}

func TestJaroLongStringsNoPanic(t *testing.T) {
	long := make([]rune, 200)
	for i := range long {
		long[i] = 'a' + rune(i%26)
	}
	s := string(long)
	if got := JaroWinkler(s, s[1:]); got <= 0 || got > 1 {
		t.Fatalf("got %v", got)
	}
}
