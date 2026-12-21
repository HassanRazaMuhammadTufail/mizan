package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules/synthsrc"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// recallFloor is the least per-rule recall accepted on the small populations.
const recallFloor = 0.9

func evalSeed(t *testing.T, seed uint64, cfg rules.Config) Report {
	t.Helper()
	ds, err := synth.Generate(synth.Config{Seed: seed, Customers: 800, Days: 90})
	if err != nil {
		t.Fatal(err)
	}
	events, err := synthsrc.Events(ds)
	if err != nil {
		t.Fatal(err)
	}
	alerts, _, err := rules.Run(cfg, events)
	if err != nil {
		t.Fatal(err)
	}
	insts, err := instances(ds.Labels)
	if err != nil {
		t.Fatal(err)
	}
	return Evaluate(alerts, insts, len(events))
}

func TestRecallAndOneAlertPerInstance(t *testing.T) {
	for _, seed := range []uint64{101, 202} { // neither is a tuning seed
		rep := evalSeed(t, seed, rules.DefaultConfig())
		for _, r := range rep.Rules {
			if r.Instances == 0 {
				t.Errorf("seed %d %s: no planted instances", seed, r.Rule)
				continue
			}
			if r.Recall() < recallFloor {
				t.Errorf("seed %d %s: recall %.2f below floor %.2f", seed, r.Rule, r.Recall(), recallFloor)
			}
			if r.Exactly != r.Detected || r.Duplicate != 0 {
				t.Errorf("seed %d %s: want exactly one alert per detected instance, got exactly=%d detected=%d dup=%d",
					seed, r.Rule, r.Exactly, r.Detected, r.Duplicate)
			}
		}
		for _, h := range rep.HN {
			if h.Instances == 0 {
				t.Errorf("seed %d %s: no hard negatives planted", seed, h.Typology)
			}
		}
	}
}

func TestPayrollExclusionMattersForNewLandlord(t *testing.T) {
	cfg := rules.DefaultConfig()
	cfg.RapidInOut.IncludePayroll = true
	cfg.RapidInOut.OutPercent = 60 // also loosen the percentage the landlord deposit (70-85%) clears
	rep := evalSeed(t, 101, cfg)
	for _, h := range rep.HN {
		if h.Typology == "hn_payday_new_landlord" && h.Alerts == 0 {
			t.Fatal("with payroll counted and a loose percentage the new-landlord hard negatives should raise false alerts")
		}
	}
}

func TestRunPrintsTable(t *testing.T) {
	dir := t.TempDir()
	ds, err := synth.Generate(synth.Config{Seed: 5, Customers: 300, Days: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := synth.Write(ds, func(name string) (io.WriteCloser, error) { return os.Create(filepath.Join(dir, name)) }); err != nil { // #nosec G304 -- test temp dir
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"--data", dir}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"structuring", "rapid_in_out", "velocity", "round_amount_ring", "dormant_reactivation", "overall", "hn_eid_spend"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if err := run(nil, &out); err == nil {
		t.Error("--data is required")
	}
}
