package main

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// writeReport generates one population per seed and writes the results as
// markdown. It holds nothing that varies between runs (no times or speeds),
// so the committed copy can be compared byte for byte.
func writeReport(w io.Writer, cfg rules.Config, seeds []uint64, customers, days int) error {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("Rule settings %s%s. Each population: %d customers, %d days.\n", cfg.Fingerprint(), changed(cfg), customers, days)
	for _, seed := range seeds {
		ds, err := synth.Generate(synth.Config{Seed: seed, Customers: customers, Days: days})
		if err != nil {
			return err
		}
		rep, _, err := score(cfg, ds)
		if err != nil {
			return err
		}
		p("\n### Seed %d\n\n%d events, %d labelled instances, %d alerts.\n\n", seed, rep.Events, rep.Instances, rep.Alerts)
		p("| Rule | Planted | Found | Recall | Alerts | Precision | Repeat alerts | False: on another planted pattern | False: on a look-alike | False: on ordinary customers |\n")
		p("|---|---|---|---|---|---|---|---|---|---|\n")
		for _, r := range append(append([]RuleRow(nil), rep.Rules...), rep.Total) {
			p("| %s | %d | %d | %s | %d | %s | %d | %d%s | %d | %d |\n", r.Rule, r.Instances, r.Detected, share(r.Detected, r.Instances),
				r.Alerts, share(r.Detected, r.Alerts), r.Duplicate, r.CrossTyp, counts(r.CrossBy), r.HNAlerts, r.OtherFP)
		}
		p("\n| Legitimate look-alike | Planted | Flagged | False alerts |\n|---|---|---|---|\n")
		for _, h := range rep.HN {
			p("| %s | %d | %d | %d%s |\n", h.Typology, h.Instances, h.Flagged, h.Alerts, counts(h.ByRule))
		}
	}
	return nil
}

// share is a ratio to three places; "n/a" when there is nothing to divide by.
func share(a, b int) string {
	if b == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.3f", ratio(a, b))
}

// counts renders " (ring 17)", or nothing for an empty map.
func counts(m map[string]int) string {
	var by []string
	for k, n := range m {
		by = append(by, fmt.Sprintf("%s %d", k, n))
	}
	if len(by) == 0 {
		return ""
	}
	sort.Strings(by)
	return " (" + strings.Join(by, ", ") + ")"
}
