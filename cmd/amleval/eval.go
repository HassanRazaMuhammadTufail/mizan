package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// ruleTypology maps each rule to the planted typology it is meant to find.
var ruleTypology = map[string]string{
	rules.RuleStructuring: synth.Structuring,
	rules.RuleRapidInOut:  synth.Funnel,
	rules.RuleVelocity:    synth.Velocity,
	rules.RuleRing:        synth.Ring,
	rules.RuleDormant:     synth.Dormant,
}

var hardNegatives = []string{synth.HNBusiness, synth.HNEid, synth.HNNewLandlord}

type instance struct {
	id, typology string
	suspicious   bool
	customers    map[string]bool
	start, end   time.Time
}

// readJSONL decodes every line of dir/name into a T.
func readJSONL[T any](dir, name string) ([]T, error) {
	f, err := os.Open(filepath.Join(dir, filepath.Base(name))) // #nosec G304 -- fixed names under the user-supplied directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, v)
	}
	return out, sc.Err()
}

// loadDataset reads the files the evaluation needs (not customers: no names).
func loadDataset(dir string) (*synth.Dataset, error) {
	ds := &synth.Dataset{}
	var err error
	if ds.Accounts, err = readJSONL[synth.Account](dir, synth.FileAccounts); err != nil {
		return nil, err
	}
	if ds.Payees, err = readJSONL[synth.Payee](dir, synth.FilePayees); err != nil {
		return nil, err
	}
	if ds.Transactions, err = readJSONL[synth.Transaction](dir, synth.FileTransactions); err != nil {
		return nil, err
	}
	if ds.Labels, err = readJSONL[synth.Label](dir, synth.FileLabels); err != nil {
		return nil, err
	}
	return ds, nil
}

func instances(labels []synth.Label) ([]*instance, error) {
	byID := map[string]*instance{}
	var order []string
	for _, l := range labels {
		in := byID[l.InstanceID]
		if in == nil {
			s, err := time.Parse(time.RFC3339, l.WindowStart)
			if err != nil {
				return nil, err
			}
			e, err := time.Parse(time.RFC3339, l.WindowEnd)
			if err != nil {
				return nil, err
			}
			in = &instance{id: l.InstanceID, typology: l.Typology, suspicious: l.Suspicious, customers: map[string]bool{}, start: s, end: e}
			byID[l.InstanceID] = in
			order = append(order, l.InstanceID)
		}
		in.customers[l.CustomerID] = true
	}
	out := make([]*instance, len(order))
	for i, id := range order {
		out[i] = byID[id]
	}
	return out, nil
}

// RuleRow is the per-rule result.
type RuleRow struct {
	Rule      string
	Instances int // planted instances of the rule's typology
	Detected  int // of those, with at least one matching alert
	Exactly   int // of those, with exactly one matching alert
	Alerts    int // alerts raised by the rule
	Duplicate int // matching alerts beyond the first for an instance
	CrossTyp  int // alert matched a planted instance of another suspicious typology
	HNAlerts  int // alert matched a hard negative (and no instance of its own typology)
	OtherFP   int // alert matched no labelled instance
	// CrossBy counts cross-typology alerts by the typology they landed on.
	CrossBy map[string]int
}

// Precision is detected instances over alerts: duplicates and false alerts
// both lower it.
func (r RuleRow) Precision() float64 { return ratio(r.Detected, r.Alerts) }

// Recall is detected instances over planted instances.
func (r RuleRow) Recall() float64 { return ratio(r.Detected, r.Instances) }

// HNRow is the per hard-negative-type result.
type HNRow struct {
	Typology  string
	Instances int
	Flagged   int            // instances with at least one false alert
	Alerts    int            // false alerts on them
	ByRule    map[string]int // false alerts by rule
}

// Report is the full evaluation.
type Report struct {
	Rules  []RuleRow
	Total  RuleRow
	HN     []HNRow
	Events int
	Alerts int
	// Instances counts every labelled instance, look-alikes included.
	Instances int
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func overlaps(as, ae, bs, be time.Time) bool { return !ae.Before(bs) && !be.Before(as) }

func match(a rules.Alert, in *instance) bool {
	if !overlaps(a.Start, a.End, in.start, in.end) {
		return false
	}
	for _, c := range a.Customers {
		if in.customers[c] {
			return true
		}
	}
	return false
}

// Evaluate matches alerts to labelled instances by customer, typology and
// window overlap.
func Evaluate(alerts []rules.Alert, insts []*instance, events int) Report {
	byCust := map[string][]*instance{}
	for _, in := range insts {
		for c := range in.customers {
			byCust[c] = append(byCust[c], in)
		}
	}
	rows := map[string]*RuleRow{}
	for _, id := range rules.RuleIDs {
		rows[id] = &RuleRow{Rule: id, CrossBy: map[string]int{}}
	}
	hn := map[string]*HNRow{}
	for _, t := range hardNegatives {
		hn[t] = &HNRow{Typology: t, ByRule: map[string]int{}}
	}
	matched := map[string]map[string]int{} // rule -> instance -> matching alerts
	hnFlag := map[string]bool{}
	for _, in := range insts {
		if in.suspicious {
			if r := rows[ruleFor(in.typology)]; r != nil {
				r.Instances++
			}
		} else if h := hn[in.typology]; h != nil {
			h.Instances++
		}
	}
	for _, a := range alerts {
		r := rows[a.Rule]
		r.Alerts++
		var own, cross, neg *instance
		seen := map[string]bool{}
		for _, c := range a.Customers {
			for _, in := range byCust[c] {
				if seen[in.id] || !match(a, in) {
					continue
				}
				seen[in.id] = true
				switch {
				case in.suspicious && in.typology == ruleTypology[a.Rule]:
					if own == nil || in.id < own.id {
						own = in
					}
				case in.suspicious:
					if cross == nil || in.id < cross.id {
						cross = in
					}
				default:
					if neg == nil || in.id < neg.id {
						neg = in
					}
				}
			}
		}
		switch {
		case own != nil:
			if matched[a.Rule] == nil {
				matched[a.Rule] = map[string]int{}
			}
			matched[a.Rule][own.id]++
		case neg != nil:
			r.HNAlerts++
			h := hn[neg.typology]
			h.Alerts++
			h.ByRule[a.Rule]++
			hnFlag[neg.id] = true
		case cross != nil:
			r.CrossTyp++
			r.CrossBy[cross.typology]++
		default:
			r.OtherFP++
		}
	}
	for _, in := range insts {
		if !in.suspicious && hnFlag[in.id] {
			hn[in.typology].Flagged++
		}
	}
	rep := Report{Events: events, Alerts: len(alerts)}
	for _, id := range rules.RuleIDs {
		r := rows[id]
		for _, n := range matched[id] {
			r.Detected++
			if n == 1 {
				r.Exactly++
			}
			r.Duplicate += n - 1
		}
		rep.Rules = append(rep.Rules, *r)
		t := &rep.Total
		t.Instances += r.Instances
		t.Detected += r.Detected
		t.Exactly += r.Exactly
		t.Alerts += r.Alerts
		t.Duplicate += r.Duplicate
		t.CrossTyp += r.CrossTyp
		t.HNAlerts += r.HNAlerts
		t.OtherFP += r.OtherFP
	}
	rep.Total.Rule = "overall"
	for _, t := range hardNegatives {
		rep.HN = append(rep.HN, *hn[t])
	}
	return rep
}

func ruleFor(typology string) string {
	for r, t := range ruleTypology {
		if t == typology {
			return r
		}
	}
	return ""
}

// Print renders the report as text tables.
func (rep Report) Print(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "rule\tinstances\tdetected\texactly-1\talerts\tdup\tcross-typology\thard-neg\tother-FP\tprecision\trecall")
	row := func(r RuleRow) {
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%.3f\t%.3f\n", r.Rule, r.Instances, r.Detected, r.Exactly,
			r.Alerts, r.Duplicate, r.CrossTyp, r.HNAlerts, r.OtherFP, r.Precision(), r.Recall())
	}
	for _, r := range rep.Rules {
		row(r)
	}
	row(rep.Total)
	_ = tw.Flush()
	_, _ = fmt.Fprintln(w, "\nprecision = instances detected / alerts raised (duplicates and false alerts both count against it); recall = instances detected / planted instances.")
	for _, r := range rep.Rules {
		if len(r.CrossBy) > 0 {
			var by []string
			for t, n := range r.CrossBy {
				by = append(by, fmt.Sprintf("%s=%d", t, n))
			}
			sort.Strings(by)
			_, _ = fmt.Fprintf(w, "cross-typology alerts of %s landed on: %s\n", r.Rule, strings.Join(by, " "))
		}
	}
	_, _ = fmt.Fprintln(w, "\nhard negatives (legitimate look-alikes): false alerts per type")
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "hard negative\tinstances\tflagged\tfalse alerts\tby rule")
	for _, h := range rep.HN {
		var by []string
		for _, id := range rules.RuleIDs {
			if n := h.ByRule[id]; n > 0 {
				by = append(by, fmt.Sprintf("%s=%d", id, n))
			}
		}
		sort.Strings(by)
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%s\n", h.Typology, h.Instances, h.Flagged, h.Alerts, strings.Join(by, " "))
	}
	_ = tw.Flush()
}
