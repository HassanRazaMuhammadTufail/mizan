package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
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
	for _, args := range [][]string{nil, {"--data", dir, "--report"}, {"--report", "--seeds", "7,x"}, {"--data", dir, "--rules", "/nonexistent"}} {
		if err := run(args, &out); err == nil {
			t.Errorf("%v: want an error", args)
		}
	}

	// The report's in-memory populations score as the files cmd/synth writes.
	loaded, err := loadDataset(dir)
	if err != nil {
		t.Fatal(err)
	}
	fromFiles, _, err := score(rules.DefaultConfig(), loaded)
	if err != nil {
		t.Fatal(err)
	}
	inMemory, _, err := score(rules.DefaultConfig(), ds)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromFiles, inMemory) {
		t.Errorf("files: %+v\nmemory: %+v", fromFiles, inMemory)
	}
}

// TestRulesFile: --rules scores the settings file's thresholds, says which
// they are, and refuses a file the service would refuse.
func TestRulesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.json")
	report := func(file string) (string, error) {
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := run([]string{"--report", "--seeds", "5", "--customers", "300", "--rules", path}, &out)
		return out.String(), err
	}
	same, err := report(`{}`)
	if err != nil || !strings.Contains(same, "(the defaults)") || strings.Contains(same, "| structuring | 3 | 0 | 0.000 |") {
		t.Fatalf("defaults: %v\n%s", err, same)
	}
	// 200 transfers in the window: no planted instance has that many.
	strict, err := report(`{"structuring": {"min_count": 200}}`)
	if err != nil || !strings.Contains(strict, "structuring.min_count=200 (default 5)") ||
		!strings.Contains(strict, "| structuring | 3 | 0 | 0.000 | 0 | n/a |") {
		t.Fatalf("strict: %v\n%s", err, strict)
	}
	if _, err := report(`{"structuring": {"min_cuont": 4}}`); err == nil || !strings.Contains(err.Error(), "structuring.min_cuont") {
		t.Errorf("a file the service refuses: %v", err)
	}
}

// TestCommittedReportIsCurrent: the results in docs/design/aml-rules-eval.md
// are exactly what the command writes now, at full size (2,000 customers, 90
// days per seed). Regenerate with `go run ./cmd/amleval --report` and paste.
func TestCommittedReportIsCurrent(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"--report"}, &out); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile("../../docs/design/aml-rules-eval.md")
	if err != nil {
		t.Fatal(err)
	}
	const begin, end = "<!-- BEGIN amleval output -->\n", "<!-- END amleval output -->"
	s := string(doc)
	i, j := strings.Index(s, begin), strings.Index(s, end)
	if i < 0 || j < i {
		t.Fatal("markers not found in the doc")
	}
	if s[i+len(begin):j] != out.String() {
		t.Fatalf("the committed results are stale; regenerate them.\n--- now ---\n%s", out.String())
	}
}
