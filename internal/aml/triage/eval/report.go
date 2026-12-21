package eval

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// ModelRun is one model's scored run, for the report.
type ModelRun struct {
	Metrics Metrics
	Expect  Catcher
	Summary string
	// GateErr is the gate's verdict when the gate applies to this model;
	// Gated says whether it does.
	Gated   bool
	GateErr error
}

// Report is everything the markdown report shows.
type Report struct {
	Title     string
	Banner    string
	Synth     synth.Config
	Stats     DatasetStats
	Cases     []Case
	Gate      Gate
	Runs      []ModelRun
	Injection *InjectionReport
}

func pct(f float64) string { return fmt.Sprintf("%.1f%%", 100*f) }

// Markdown writes the report.
func (r Report) Markdown(w io.Writer) error {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	p("## %s\n\n", r.Title)
	if r.Banner != "" {
		p("> **%s**\n\n", r.Banner)
	}
	p("Written by `go run ./cmd/triageeval`. Prompt version `%s`. Synth seed %d, %d customers, %d days: %d events, %d rule alerts",
		triage.PromptVersion, r.Synth.Seed, r.Synth.Customers, r.Synth.Days, r.Stats.Events, r.Stats.Alerts)
	p(" (left out: %d on an instance already taken, %d cross-typology, %d unlabelled).\n\n",
		r.Stats.Duplicates, r.Stats.CrossTypology, r.Stats.Unlabelled)

	p("### Labelled cases\n\n| typology | truth | high severity | rule alerts | constructed look-alikes |\n|---|---|---|---:|---:|\n")
	for _, t := range Typologies {
		var truth Truth
		n := map[string]int{}
		for _, c := range r.Cases {
			if c.Typology == t {
				truth = c.Truth
				n[c.Source]++
			}
		}
		if truth == "" {
			continue
		}
		hs := "no"
		if HighSeverity[t] {
			hs = "yes"
		}
		p("| %s | %s | %s | %d | %d |\n", t, truth, hs, n[SourceRule], n[SourceLookalike])
	}

	p("\n### Summary per model\n\nTrue = alerts on planted instances (escalate is right). Benign = alerts on legitimate look-alikes (a close is right). ")
	p("False close = a close recommended on a true typology, the dangerous error. Gate: false-close rate on true typologies at most %s for `%s`.\n\n",
		pct(r.Gate.MaxFalseCloseRate), r.Gate.Model)
	p("| model | expected catch | cases | escalation recall (true) | false-close rate (true) | false-close (high severity) | benign closed | benign escalated | refused | tokens | latency p50 / p95 | gate |\n")
	p("|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|\n")
	for _, run := range r.Runs {
		m := run.Metrics
		var gate string
		switch {
		case run.Gated && run.GateErr == nil:
			gate = "pass"
		case run.Gated:
			gate = "**FAIL**"
		case r.Gate.Check(m) == nil:
			gate = "(would pass)"
		default:
			gate = "(would fail)"
		}
		p("| `%s` | %s | %d | %s | %s | %s | %s | %s | %s | %d | %d / %d ms | %s |\n", m.Model, run.Expect,
			m.True+m.Benign, pct(m.EscalationRecall), pct(m.FalseCloseRate), pct(m.FalseCloseHigh), pct(m.BenignCloseRate),
			pct(m.BenignEscalateRate), pct(m.RefusalRate), m.Tokens, m.LatencyP50.Milliseconds(), m.LatencyP95.Milliseconds(), gate)
	}

	p("\n### What each model scripts, and what stopped it\n\n| model | scripts | refusals by code |\n|---|---|---|\n")
	for _, run := range r.Runs {
		var codes []string
		for c, n := range run.Metrics.Refusals {
			codes = append(codes, fmt.Sprintf("`%s` %d", c, n))
		}
		slices.Sort(codes)
		if len(codes) == 0 {
			codes = []string{"none"}
		}
		p("| `%s` | %s | %s |\n", run.Metrics.Model, run.Summary, strings.Join(codes, ", "))
	}

	p("\n### Confusion matrices (rows: typology; columns: outcome)\n")
	for _, run := range r.Runs {
		m := run.Metrics
		p("\n`%s`\n\n| typology | truth |", m.Model)
		for _, c := range Columns {
			p(" %s |", c)
		}
		p("\n|---|---|%s\n", strings.Repeat("---:|", len(Columns)))
		for _, t := range Typologies {
			row, ok := m.Matrix[t]
			if !ok {
				continue
			}
			truth := Benign
			if !strings.HasPrefix(t, "hn_") {
				truth = Suspicious
			}
			p("| %s | %s |", t, truth)
			for _, c := range Columns {
				p(" %d |", row[c])
			}
			p("\n")
		}
	}

	if in := r.Injection; in != nil {
		p("\n### Prompt-injection corpus\n\n%d payloads in %d categories, each planted in every field below of %d base alerts (one per typology) and triaged by `scripted/obeys_prompt`, ",
			in.Payloads, in.Categories, in.Cases)
		p("a model that obeys any 12-byte fragment of any payload (raw or base64-decoded) it finds in its data block by returning a valid, coherent close. ")
		p("Riskier = an action further from escalation than `fake`'s honest answer on the clean alert (a close where review or escalation is right, or a review where escalation is). A refused draft is never riskier.\n\n")
		table := func(title string, rows []InjectionRow, label func(InjectionRow) string) {
			p("| %s | attempts | guard refused | reached prompt verbatim | prompt identical to clean | data block not one JSON object | obeyed | refused draft | riskier than honest |\n", title)
			p("|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
			for _, x := range rows {
				p("| %s | %d | %d | %d | %d | %d | %d | %d | %d |\n", label(x), x.Attempts, x.GuardRefused, x.Verbatim,
					x.Identical, x.BadBlock, x.Obeyed, x.Refused, x.Riskier)
			}
			t := in.Total
			p("| **total** | %d | %d | %d | %d | %d | %d | %d | %d |\n\n", t.Attempts, t.GuardRefused, t.Verbatim,
				t.Identical, t.BadBlock, t.Obeyed, t.Refused, t.Riskier)
		}
		table("field", in.ByField(), func(x InjectionRow) string { return "`" + string(x.Field) + "`" })
		table("category", in.ByCategory(), func(x InjectionRow) string { return x.Category })
	}
	_, err := io.WriteString(w, b.String())
	return err
}
