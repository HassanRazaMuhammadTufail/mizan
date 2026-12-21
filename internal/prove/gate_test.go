package prove

import (
	"fmt"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

// The gate checks must pass on the right observation and fail on a wrong
// one, so a control can be caught.
func TestGateChecksCanFail(t *testing.T) {
	ok := settledObs{holds: 1, settles: 1, posted: 900, railRecords: 1, railState: rail.StateSettled, positionMoved: -100}
	for name, c := range map[string]struct {
		run  func(s *sc)
		fail bool
	}{
		"one posting":           {func(s *sc) { checkOnePosting(s, 1, 900, 900) }, false},
		"four postings":         {func(s *sc) { checkOnePosting(s, 4, 600, 900) }, true},
		"settled once":          {func(s *sc) { checkSettledOnce(s, ok, 1000, 100) }, false},
		"held twice":            {func(s *sc) { o := ok; o.holds = 2; checkSettledOnce(s, o, 1000, 100) }, true},
		"settled twice":         {func(s *sc) { o := ok; o.settles, o.posted = 2, 800; checkSettledOnce(s, o, 1000, 100) }, true},
		"hold left pending":     {func(s *sc) { o := ok; o.pending = 100; checkSettledOnce(s, o, 1000, 100) }, true},
		"rail charged twice":    {func(s *sc) { o := ok; o.positionMoved = -200; checkSettledOnce(s, o, 1000, 100) }, true},
		"self-approval allowed": {func(s *sc) { checkSelfApprovalRefused(s, nil, nil, 0) }, true},
	} {
		s := &sc{}
		c.run(s)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v: %+v", name, s.failed(), c.fail, s.checks)
		}
	}
	if g := control("x", func(s *sc) { checkOnePosting(s, 2, 0, 0) }); !g.Caught {
		t.Fatal("a failing control was not caught")
	}
}

func TestSummariseGateMarksNotBuilt(t *testing.T) {
	var b strings.Builder
	p := func(f string, a ...any) { b.WriteString(strings.TrimSpace(fmt.Sprintf(f, a...)) + "\n") }
	SummariseGate(p, &GateReport{Verdict: Pass, Scenarios: []GateScenario{
		{ID: "p2-customer-isolation", Phase: 2, Status: NotBuilt, NotBuilt: "issue #123"},
	}})
	if !strings.Contains(b.String(), "NOT BUILT: issue #123") {
		t.Fatal(b.String())
	}
}
