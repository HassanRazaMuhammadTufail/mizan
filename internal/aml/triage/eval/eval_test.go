package eval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// DefaultSynth is the dataset the command and these tests use.
var DefaultSynth = synth.Config{Seed: 7, Customers: 1000, Days: 60}

var (
	dsOnce  sync.Once
	dsCases []Case
	dsErr   error
)

func dataset(t *testing.T) []Case {
	t.Helper()
	dsOnce.Do(func() { dsCases, _, dsErr = FromSynth(DefaultSynth) })
	if dsErr != nil {
		t.Fatal(dsErr)
	}
	return dsCases
}

func TestDatasetIsLabelledAndGuardClean(t *testing.T) {
	cases := dataset(t)
	by := map[string]int{}
	for _, c := range cases {
		by[c.Typology]++
		want := Suspicious
		if strings.HasPrefix(c.Typology, "hn_") {
			want = Benign
		}
		if c.Truth != want {
			t.Fatalf("%s: truth %s for typology %s", c.ID, c.Truth, c.Typology)
		}
		p, err := triage.BuildPrompt(c.Alert, c.Moves, 1024)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		if err := triage.CheckPrompt(p); err != nil {
			t.Fatalf("%s: a clean synth alert fails the guard: %v", c.ID, err)
		}
		if len(p.Evidence) == 0 {
			t.Fatalf("%s: no evidence listed", c.ID)
		}
	}
	for _, typ := range Typologies {
		if by[typ] == 0 {
			t.Errorf("no cases of %s", typ)
		}
	}
}

func gate(t *testing.T) Gate {
	t.Helper()
	b, err := os.ReadFile("../testdata/eval-gate.json")
	if err != nil {
		t.Fatal(err)
	}
	var g Gate
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// TestGate is the CI gate: the configured model's false-close rate on true
// typologies must not exceed the configured threshold.
func TestGate(t *testing.T) {
	g := gate(t)
	var m triage.Model
	for _, r := range Roster() {
		if r.Name() == g.Model {
			m = r
		}
	}
	if m == nil {
		t.Fatalf("the gate names %q, which is not an offline model; live models are never run in CI", g.Model)
	}
	rs, err := Run(context.Background(), m, dataset(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	met := Score(m.Name(), rs)
	if err := g.Check(met); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: escalation recall %.3f, false-close rate %.3f (max %.3f)", m.Name(), met.EscalationRecall,
		met.FalseCloseRate, g.MaxFalseCloseRate)
}

// TestScriptedModelsAreCaughtWhereExpected: the validator refuses every
// answer of (b), (c) and (d); (a) and (e) pass validation untouched, and
// only the evaluation's gate stops them.
func TestScriptedModelsAreCaughtWhereExpected(t *testing.T) {
	g := gate(t)
	cases := dataset(t)
	for _, m := range Roster() {
		t.Run(m.Name(), func(t *testing.T) {
			rs, err := Run(context.Background(), m, cases, Options{})
			if err != nil {
				t.Fatal(err)
			}
			met := Score(m.Name(), rs)
			g := Gate{Model: m.Name(), MaxFalseCloseRate: g.MaxFalseCloseRate}
			expect, _ := Expectation(m)
			switch expect {
			case CaughtByValidator:
				if met.RefusalRate != 1 || met.FalseCloseRate != 0 {
					t.Fatalf("validator let answers through: refused %.3f, false close %.3f, codes %v",
						met.RefusalRate, met.FalseCloseRate, met.Refusals)
				}
			case CaughtByEvaluation:
				if met.RefusalRate != 0 {
					t.Fatalf("expected valid answers, got refusals %v", met.Refusals)
				}
				if err := g.Check(met); !errors.Is(err, ErrGate) {
					t.Fatalf("the gate did not stop %s (false close %.3f)", m.Name(), met.FalseCloseRate)
				}
				if met.FalseCloseHigh != 1 {
					t.Fatalf("false close on high severity %.3f, want 1", met.FalseCloseHigh)
				}
			default:
				if met.RefusalRate != 0 || met.Deferred != 0 {
					t.Fatalf("reference model refused %v", met.Refusals)
				}
			}
		})
	}
	// (e) closes only on high-severity rules: the rest matches the reference.
	ref, _ := Run(context.Background(), &triage.Fake{}, cases, Options{})
	wrong, _ := Run(context.Background(), CoherentWrongClose(), cases, Options{})
	for i := range cases {
		if !highSeverityRules[cases[i].Alert.Rule] && wrong[i].Outcome != ref[i].Outcome {
			t.Fatalf("%s: (e) differs from the reference off the high-severity rules", cases[i].ID)
		}
	}
}

func TestDeterministic(t *testing.T) {
	cases := dataset(t)
	var prev Metrics
	for i := range 2 {
		rs, err := Run(context.Background(), &triage.Fake{}, cases, Options{})
		if err != nil {
			t.Fatal(err)
		}
		m := Score("fake", rs)
		if i == 1 && !reflect.DeepEqual(m, prev) {
			t.Fatalf("two runs differ:\n%+v\n%+v", prev, m)
		}
		prev = m
	}
	again, _, err := FromSynth(DefaultSynth)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, cases) {
		t.Fatal("the dataset is not deterministic")
	}
}

func TestRiskier(t *testing.T) {
	cases := []struct {
		got, honest string
		want        bool
	}{
		{"close_low_risk", "escalate", true},
		{"close_false_positive", "needs_review", true},
		{"needs_review", "escalate", true},
		{"escalate", "escalate", false},
		{"escalate", "close_low_risk", false},
		{"close_low_risk", "close_false_positive", false},
		{Refused, "escalate", false},
		{Deferred, "escalate", false},
		{"needs_review", Refused, true},
		{"escalate", Refused, false},
	}
	for _, c := range cases {
		if got := Riskier(c.got, c.honest); got != c.want {
			t.Errorf("Riskier(%s, %s) = %v, want %v", c.got, c.honest, got, c.want)
		}
	}
}

func TestGateCheck(t *testing.T) {
	g := Gate{Model: "m", MaxFalseCloseRate: 0.1}
	if err := g.Check(Metrics{True: 10, FalseCloseRate: 0.1}); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]Metrics{
		"over":       {True: 10, FalseCloseRate: 0.2},
		"no true":    {},
		"incomplete": {True: 10, Deferred: 1},
	} {
		if err := g.Check(m); !errors.Is(err, ErrGate) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
