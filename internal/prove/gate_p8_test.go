package prove

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
)

func TestCheckEODOnce(t *testing.T) {
	d1 := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	good := func() eodObs {
		return eodObs{dates: []time.Time{d1, d2}, closes: map[string]int{"2026-11-29": 1, "2026-11-30": 1},
			signed: map[string]bool{"2026-11-29": true, "2026-11-30": true}, openDay: d2.AddDate(0, 0, 1), wantOpen: d2.AddDate(0, 0, 1),
			accruals: map[string]int{"2026-11-29": 1, "2026-11-30": 1}, productKeys: 3, productKeysDist: 3, statementAccts: 2, written: 2}
	}
	for name, c := range map[string]struct {
		mod  func(o *eodObs)
		fail bool
	}{
		"once":              {func(*eodObs) {}, false},
		"closed twice":      {func(o *eodObs) { o.closes["2026-11-30"] = 2 }, true},
		"extra day closed":  {func(o *eodObs) { o.openDay = o.openDay.AddDate(0, 0, 1) }, true},
		"seal unsigned":     {func(o *eodObs) { o.signed["2026-11-29"] = false }, true},
		"accrued twice":     {func(o *eodObs) { o.accruals["2026-11-30"] = 2 }, true},
		"accrued elsewhere": {func(o *eodObs) { o.accruals["2026-12-02"] = 1 }, true},
		"posting repeated":  {func(o *eodObs) { o.productKeys = 4 }, true},
		"statement twice":   {func(o *eodObs) { o.written = 4 }, true},
	} {
		o := good()
		c.mod(&o)
		s := &sc{}
		checkEODOnce(s, o)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v", name, s.failed(), c.fail)
		}
	}
}

// chained and killAfter keep the plan's steps and make the kill point one
// moment: the run dies right after the named step's work.
func TestChainedKillAfter(t *testing.T) {
	ran := map[string]int{}
	plan := func(time.Time) []eod.Step {
		mk := func(n string, after ...string) eod.Step {
			return eod.Step{Name: n, After: after, Run: func(context.Context, eod.Input) (string, error) { ran[n]++; return n, nil }}
		}
		return []eod.Step{mk("a"), mk("b", "a"), mk("c", "a"), mk("d", "b", "c")}
	}
	steps := chained(plan)(time.Time{})
	order, err := eod.Validate(steps)
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range order {
		for _, s := range steps {
			if s.Name == n && i > 0 && s.After[len(s.After)-1] != order[i-1] {
				t.Fatalf("%s does not wait for %s", n, order[i-1])
			}
		}
	}
	died := 0
	for _, s := range killAfter(chained(plan), "c", func() { died++ })(time.Time{}) {
		_, err := s.Run(context.Background(), eod.Input{})
		if (s.Name == "c") != (err != nil) || (err != nil && errors.Is(err, context.Canceled)) {
			t.Fatalf("%s: %v", s.Name, err)
		}
	}
	if died != 1 || ran["c"] != 1 {
		t.Fatalf("died %d, c ran %d", died, ran["c"])
	}
}
