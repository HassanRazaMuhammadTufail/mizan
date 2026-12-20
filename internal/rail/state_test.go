package rail

import (
	"math/rand"
	"testing"
	"time"
)

func TestTransitions(t *testing.T) {
	allowed := map[[2]State]bool{
		{StateReceived, StateSettled}:  true,
		{StateReceived, StateRejected}: true,
		{StateReceived, StateDropped}:  true,
		{StateDropped, StateReceived}:  true,
	}
	states := []State{StateReceived, StateSettled, StateRejected, StateDropped}
	for _, from := range states {
		for _, to := range states {
			err := transition(from, to)
			if allowed[[2]State{from, to}] != (err == nil) {
				t.Errorf("%s -> %s: err = %v, allowed = %v", from, to, err, allowed[[2]State{from, to}])
			}
		}
	}
}

func TestFinalStatesNeverMove(t *testing.T) {
	for _, from := range []State{StateSettled, StateRejected} {
		if !from.Final() {
			t.Errorf("%s should be final", from)
		}
		for _, to := range []State{StateReceived, StateSettled, StateRejected, StateDropped} {
			if transition(from, to) == nil {
				t.Errorf("%s -> %s allowed", from, to)
			}
		}
	}
	if StateReceived.Final() || StateDropped.Final() {
		t.Error("received and dropped are not final")
	}
}

func seeded(seed int64) *rand.Rand {
	return rand.New(rand.NewSource(seed)) //nolint:gosec // seeded on purpose: the tests need repeatable faults
}

func decide(f *faults, rng *rand.Rand) plan { return f.decide(rng, "MIZNAEA0", "u", nil) }

func TestPlanConflictsAndCounters(t *testing.T) {
	f := newFaults()
	for _, m := range []Mode{ModeDrop, ModeDuplicate, ModeFail, ModeDelay} {
		r := Rule{Mode: m, Delay: Duration(time.Millisecond)}
		if _, err := f.add(r); err != nil {
			t.Fatal(err)
		}
	}
	p := decide(f, seeded(1))
	if !p.drop || p.duplicate || p.failCode != "" || p.delay != time.Millisecond {
		t.Fatalf("plan = %+v: drop must win over duplicate and fail, delay stays", p)
	}
	c := f.counters()
	if c.Applied[ModeDrop] != 1 || c.Applied[ModeDelay] != 1 || c.Applied[ModeFail] != 0 || c.Applied[ModeDuplicate] != 0 {
		t.Fatalf("counters = %+v: only effective modes count", c.Applied)
	}
	if c.ByParticipant["MIZNAEA0"][ModeDrop] != 1 {
		t.Fatalf("by participant = %+v", c.ByParticipant)
	}
}

func TestRuleScopeAndOneShot(t *testing.T) {
	f := newFaults()
	if _, err := f.add(Rule{Mode: ModeFail, Code: "AC01", Participant: "FKRLAEA0XXX"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.add(Rule{Mode: ModeDuplicate, UETR: "u", Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	rng := seeded(1)
	if p := decide(f, rng); p.failCode != "" || !p.duplicate {
		t.Fatalf("first: %+v (fail is another participant's, duplicate applies)", p)
	}
	if p := decide(f, rng); p.duplicate {
		t.Fatalf("second: %+v (one-shot rule must be spent)", p)
	}
	if got := f.list(); len(got) != 1 || got[0].Mode != ModeFail {
		t.Fatalf("rules = %+v", got)
	}
}

func TestSeededProbabilityRepeats(t *testing.T) {
	run := func(seed int64) []bool {
		f := newFaults()
		if _, err := f.add(Rule{Mode: ModeDrop, Probability: 0.5}); err != nil {
			t.Fatal(err)
		}
		rng := seeded(seed)
		var out []bool
		for i := 0; i < 40; i++ {
			out = append(out, decide(f, rng).drop)
		}
		return out
	}
	a, b := run(7), run(7)
	hit := 0
	for i := range a {
		if a[i] != b[i] {
			t.Fatal("same seed gave different faults")
		}
		if a[i] {
			hit++
		}
	}
	if hit == 0 || hit == len(a) {
		t.Fatalf("probability 0.5 hit %d of %d", hit, len(a))
	}
}

func TestParseHeader(t *testing.T) {
	rules, err := parseHeader("delay:200ms, duplicate,fail:AC01,late_acsc:1s")
	if err != nil || len(rules) != 4 || rules[0].Delay != Duration(200*time.Millisecond) || rules[2].Code != "AC01" {
		t.Fatalf("rules = %+v, err = %v", rules, err)
	}
	for _, bad := range []string{"explode", "delay:soon", "duplicate:1", "fail:no"} {
		if _, err := parseHeader(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestParticipantMustBeTestBIC(t *testing.T) {
	good := Participant{BIC: "MIZNAEA0XXX", Name: "payments"}
	if err := good.validate(true); err != nil {
		t.Fatal(err)
	}
	live := good
	live.BIC = "MIZNAEAAXXX"
	if live.validate(true) == nil {
		t.Error("a live BIC (location code not ending in 0) must be refused")
	}
	plain := good
	plain.CallbackURL = "http://x:1/cb"
	if plain.validate(true) == nil || plain.validate(false) != nil {
		t.Error("plain http callbacks only without mTLS")
	}
}
