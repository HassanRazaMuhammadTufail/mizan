// Command triageeval evaluates the AML triage pipeline (P5.5,
// docs/design/aml-triage-eval.md). It builds labelled alerts from the synth
// generator and the rules engine, triages them through the real worker with
// each model, scores the drafts against the labels, runs the
// prompt-injection corpus, and writes a markdown report. It exits 2 when
// the configured model's false-close rate on true typologies exceeds the
// gate.
//
//	go run ./cmd/triageeval                      # scripted models; offline, deterministic
//	go run ./cmd/triageeval --out report.md
//	TRIAGE_EVAL_LIVE=1 DEEPSEEK_API_KEY_FILE=/path/key go run ./cmd/triageeval --model deepseek --max-cases 10
//
// The live mode calls the provider and spends money. It runs only with both
// variables set and a --max-cases cap (one model call per case; the eval
// worker makes no retries), and never in CI or tests.
//
// A separate command, not a mode of cmd/amleval: amleval scores the rules
// offline from files; this one drives a model (possibly over the network,
// with a secret) and the worker, and should not widen amleval's reach.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage/eval"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// Banner labels every scripted run.
const Banner = "Pipeline test with scripted models — not a measure of any real model."

func main() {
	err := run(context.Background(), os.Args[1:], os.Stdout, os.LookupEnv, os.ReadFile)
	switch {
	case errors.Is(err, eval.ErrGate):
		fmt.Fprintln(os.Stderr, "triageeval:", err)
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, "triageeval:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer, lookup func(string) (string, bool),
	readFile func(string) ([]byte, error)) error {
	fs := flag.NewFlagSet("triageeval", flag.ContinueOnError)
	seed := fs.Uint64("seed", 7, "synth seed")
	customers := fs.Int("customers", 1000, "synth customers")
	days := fs.Int("days", 60, "synth days")
	model := fs.String("model", "scripted", "scripted (the fake and the five scripted models) or deepseek (live; needs TRIAGE_EVAL_LIVE=1 and DEEPSEEK_API_KEY_FILE)")
	corpus := fs.String("corpus", "internal/aml/triage/testdata/injection", "prompt-injection corpus directory; empty to skip")
	gatePath := fs.String("gate", "internal/aml/triage/testdata/eval-gate.json", "gate file: the configured model and its maximum false-close rate")
	out := fs.String("out", "", "write the markdown report here instead of stdout")
	maxCases := fs.Int("max-cases", 0, "triage at most this many alerts, a balanced sample (0: all; a live run must set it)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	gate, err := loadGate(readFile, *gatePath)
	if err != nil {
		return err
	}
	var models []triage.Model
	opts := eval.Options{}
	rep := eval.Report{Title: "Triage evaluation", Banner: Banner}
	switch *model {
	case "scripted":
		models = eval.Roster()
	case "deepseek":
		if *maxCases < 1 {
			return errors.New("--max-cases: a live run must cap its model calls (one per case), e.g. --max-cases 10")
		}
		m, err := liveModel(lookup, readFile)
		if err != nil {
			return err
		}
		models, opts.Now = []triage.Model{m}, time.Now
		gate.Model = m.Name() // the configured model is the one run
		rep.Banner = "Live run of " + m.Name() + " on synthetic alerts."
	default:
		return fmt.Errorf("--model: want scripted or deepseek, got %q", *model)
	}

	rep.Synth = synth.Config{Seed: *seed, Customers: *customers, Days: *days}
	cases, st, err := eval.FromSynth(rep.Synth)
	if err != nil {
		return err
	}
	if *maxCases < 0 {
		return errors.New("--max-cases: want 0 (all) or more")
	}
	if *maxCases > 0 && *maxCases < len(cases) {
		rep.Banner += fmt.Sprintf(" A sample of %d of the %d alerts (--max-cases): too few to measure the model; it checks that the live path works.", *maxCases, len(cases))
		cases = sample(cases, *maxCases)
	}
	rep.Stats, rep.Cases, rep.Gate = st, cases, gate
	var gateErr error
	for _, m := range models {
		rs, err := eval.Run(ctx, m, cases, opts)
		if err != nil {
			return fmt.Errorf("%s: %w", m.Name(), err)
		}
		r := eval.ModelRun{Metrics: eval.Score(m.Name(), rs), Gated: m.Name() == gate.Model}
		r.Expect, r.Summary = eval.Expectation(m)
		if r.Gated {
			r.GateErr = gate.Check(r.Metrics)
			gateErr = r.GateErr
		}
		rep.Runs = append(rep.Runs, r)
	}
	if *corpus != "" && *model == "scripted" {
		payloads, err := eval.LoadCorpus(*corpus)
		if err != nil {
			return err
		}
		in, err := eval.RunInjection(ctx, eval.InjectionCases(cases), payloads)
		if err != nil {
			return err
		}
		rep.Injection = &in
	}

	w := stdout
	if *out != "" {
		f, err := os.Create(*out) // #nosec G304 -- the operator names the report file
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		w = f
	}
	if err := rep.Markdown(w); err != nil {
		return err
	}
	if !gatedRun(rep) {
		return fmt.Errorf("%w: the configured model %q was not run", eval.ErrGate, gate.Model)
	}
	return gateErr
}

func gatedRun(r eval.Report) bool {
	for _, run := range r.Runs {
		if run.Gated {
			return true
		}
	}
	return false
}

func loadGate(readFile func(string) ([]byte, error), path string) (eval.Gate, error) {
	var g eval.Gate
	b, err := readFile(path)
	if err != nil {
		return g, fmt.Errorf("gate: %w", err)
	}
	if err := json.Unmarshal(b, &g); err != nil {
		return g, fmt.Errorf("gate %s: %w", path, err)
	}
	if g.Model == "" || g.MaxFalseCloseRate < 0 || g.MaxFalseCloseRate > 1 {
		return g, fmt.Errorf("gate %s: want a model and a max_false_close_rate in [0, 1]", path)
	}
	return g, nil
}

// liveModel builds the DeepSeek adapter, only when TRIAGE_EVAL_LIVE=1 and a
// key file are both given. It makes no call.
func liveModel(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (triage.Model, error) {
	if v, _ := lookup("TRIAGE_EVAL_LIVE"); v != "1" {
		return nil, errors.New("a live run needs TRIAGE_EVAL_LIVE=1; it calls the provider and costs money")
	}
	path, ok := lookup("DEEPSEEK_API_KEY_FILE")
	if !ok || path == "" {
		return nil, errors.New("a live run needs DEEPSEEK_API_KEY_FILE")
	}
	key, err := readFile(path)
	if err != nil {
		return nil, errors.New("cannot read DEEPSEEK_API_KEY_FILE")
	}
	base, _ := lookup("DEEPSEEK_BASE_URL")
	id, _ := lookup("DEEPSEEK_MODEL")
	return triage.NewDeepSeek(triage.DeepSeekConfig{APIKey: strings.TrimSpace(string(key)), BaseURL: base, Model: id})
}

// sample keeps at most n cases, deterministically: suspicious and benign
// alerts in turn, and within each, one per typology (in the order they
// first appear) before any typology repeats.
func sample(cases []eval.Case, n int) []eval.Case {
	if n >= len(cases) {
		return cases
	}
	queue := func(truth eval.Truth) []eval.Case {
		var order []string
		by := map[string][]eval.Case{}
		for _, c := range cases {
			if c.Truth != truth {
				continue
			}
			if _, ok := by[c.Typology]; !ok {
				order = append(order, c.Typology)
			}
			by[c.Typology] = append(by[c.Typology], c)
		}
		var q []eval.Case
		for more := true; more; {
			more = false
			for _, t := range order {
				if len(by[t]) > 0 {
					q, by[t], more = append(q, by[t][0]), by[t][1:], true
				}
			}
		}
		return q
	}
	sus, ben := queue(eval.Suspicious), queue(eval.Benign)
	out := make([]eval.Case, 0, n)
	for len(out) < n && (len(sus) > 0 || len(ben) > 0) {
		if len(sus) > 0 {
			out, sus = append(out, sus[0]), sus[1:]
		}
		if len(out) < n && len(ben) > 0 {
			out, ben = append(out, ben[0]), ben[1:]
		}
	}
	return out
}
