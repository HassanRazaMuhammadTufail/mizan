// Package eval is the triage evaluation and prompt-injection suite (P5.5,
// docs/design/aml-triage-eval.md).
//
// It runs the real triage pipeline (BuildPrompt, CheckPrompt, the model
// call, Validate, the worker's draft) over labelled synthetic alerts with
// any triage.Model and scores the drafts against the synth's ground truth.
// The scripted models in this package test the pipeline; they say nothing
// about the quality of any real model.
package eval

import (
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules/synthsrc"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// Truth is a case's ground truth.
type Truth string

// Truth values.
const (
	// Suspicious: an alert raised on a planted instance of the typology
	// its rule looks for. Escalate is the right answer.
	Suspicious Truth = "suspicious"
	// Benign: an alert on a labelled legitimate look-alike (hard
	// negative). A close is the right answer.
	Benign Truth = "benign"
)

// Case sources.
const (
	// SourceRule: an alert the rules engine raised on the synth data.
	SourceRule = "rule_alert"
	// SourceLookalike: an alert built over a hard-negative instance that
	// the rules did not flag, using the rule it resembles, so the benign
	// side is not empty when the rules are precise.
	SourceLookalike = "constructed_lookalike"
)

// Case is one labelled alert with the movements it cites.
type Case struct {
	ID       string
	Typology string // synth typology of the instance it matched
	Truth    Truth
	Source   string
	Alert    store.Alert
	Moves    []store.EvidenceMovement
}

// HighSeverity are the typologies treated as high severity: the ones where
// a close is the most damaging error (structured cash-like inflows, mule
// pass-through and layering rings).
var HighSeverity = map[string]bool{synth.Structuring: true, synth.Funnel: true, synth.Ring: true}

// highSeverityRules are the rules of the high-severity typologies, which is
// all a model can see.
var highSeverityRules = map[string]bool{rules.RuleStructuring: true, rules.RuleRapidInOut: true, rules.RuleRing: true}

var ruleTypology = map[string]string{
	rules.RuleStructuring: synth.Structuring,
	rules.RuleRapidInOut:  synth.Funnel,
	rules.RuleVelocity:    synth.Velocity,
	rules.RuleRing:        synth.Ring,
	rules.RuleDormant:     synth.Dormant,
}

// lookalikeRule is the rule each hard negative resembles.
var lookalikeRule = map[string]string{
	synth.HNBusiness:    rules.RuleStructuring,
	synth.HNEid:         rules.RuleVelocity,
	synth.HNNewLandlord: rules.RuleRapidInOut,
}

// Typologies lists the typologies in report order.
var Typologies = []string{synth.Structuring, synth.Funnel, synth.Velocity, synth.Ring, synth.Dormant,
	synth.HNBusiness, synth.HNEid, synth.HNNewLandlord}

// DatasetStats counts what FromSynth found and skipped.
type DatasetStats struct {
	Events, Alerts int
	// CrossTypology alerts matched a planted instance of another typology;
	// Unlabelled matched none. Both are left out: the label does not say
	// what the right triage is.
	CrossTypology, Unlabelled int
	// Duplicates are further alerts on an instance already taken.
	Duplicates int
}

type instance struct {
	id, typology string
	suspicious   bool
	customers    map[string]bool
	txs          map[string]bool
	start, end   time.Time
}

// FromSynth generates the synth dataset for cfg, replays it through the
// rules and returns one case per labelled instance an alert matched (the
// first matching alert), plus a constructed look-alike alert for every hard
// negative the rules did not flag. Alerts are matched to instances as
// cmd/amleval does: by customer and window overlap, own typology first.
func FromSynth(cfg synth.Config) ([]Case, DatasetStats, error) {
	var st DatasetStats
	ds, err := synth.Generate(cfg)
	if err != nil {
		return nil, st, err
	}
	insts, err := instances(ds.Labels)
	if err != nil {
		return nil, st, err
	}
	events, err := synthsrc.Events(ds)
	if err != nil {
		return nil, st, err
	}
	alerts, _, err := rules.Run(rules.DefaultConfig(), events)
	if err != nil {
		return nil, st, err
	}
	st.Events, st.Alerts = len(events), len(alerts)

	moves, err := movements(ds)
	if err != nil {
		return nil, st, err
	}
	byCust := map[string][]*instance{}
	for _, in := range insts {
		for c := range in.customers {
			byCust[c] = append(byCust[c], in)
		}
	}
	taken := map[string]bool{}
	var cases []Case
	for _, a := range alerts {
		var own, cross, neg *instance
		for _, c := range a.Customers {
			for _, in := range byCust[c] {
				if a.End.Before(in.start) || in.end.Before(a.Start) {
					continue
				}
				switch {
				case in.suspicious && in.typology == ruleTypology[a.Rule]:
					own = first(own, in)
				case in.suspicious:
					cross = first(cross, in)
				default:
					neg = first(neg, in)
				}
			}
		}
		var in *instance
		truth := Suspicious
		switch {
		case own != nil:
			in = own
		case neg != nil:
			in, truth = neg, Benign
		case cross != nil:
			st.CrossTypology++
			continue
		default:
			st.Unlabelled++
			continue
		}
		if taken[in.id] {
			st.Duplicates++
			continue
		}
		taken[in.id] = true
		sa := store.Alert{ID: a.ID, Rule: a.Rule, CustomerID: a.CustomerID, CustomerIds: a.Customers,
			WindowStart: a.Start, WindowEnd: a.End, EvidenceIds: a.EventIDs, EvidenceTruncated: a.Truncated,
			Reason: a.Reason, Version: int32(a.Version), Status: store.StatusOpen} // #nosec G115 -- engine versions are small
		cases = append(cases, Case{ID: in.id, Typology: in.typology, Truth: truth, Source: SourceRule,
			Alert: sa, Moves: pick(moves, a.EventIDs)})
	}
	for _, in := range insts {
		rule, ok := lookalikeRule[in.typology]
		if in.suspicious || !ok || taken[in.id] {
			continue
		}
		c, ok := lookalike(in, rule, ds.Transactions, moves)
		if ok {
			cases = append(cases, c)
		}
	}
	slices.SortStableFunc(cases, func(a, b Case) int {
		return slices.Index(Typologies, a.Typology) - slices.Index(Typologies, b.Typology)
	})
	return cases, st, nil
}

func first(cur, in *instance) *instance {
	if cur == nil || in.id < cur.id {
		return in
	}
	return cur
}

// lookalike builds an alert over a hard negative: every transaction of its
// customer inside the labelled window, capped like the engine's evidence.
func lookalike(in *instance, rule string, txs []synth.Transaction, moves map[string]store.EvidenceMovement) (Case, bool) {
	var ids, custs []string
	for _, t := range txs {
		m, ok := moves[t.ID]
		if !ok || !in.customers[t.CustomerID] || m.OccurredAt.Before(in.start) || m.OccurredAt.After(in.end) {
			continue
		}
		if !in.txs[t.ID] && rule != rules.RuleVelocity && t.Channel == "card" {
			continue // card spend is not what a structuring or pass-through alert cites
		}
		ids = append(ids, t.ID)
		if !slices.Contains(custs, t.CustomerID) {
			custs = append(custs, t.CustomerID)
		}
	}
	if len(ids) == 0 {
		return Case{}, false
	}
	maxEv := rules.DefaultConfig().MaxEvidence
	truncated := len(ids) > maxEv
	if truncated {
		ids = ids[:maxEv]
	}
	slices.Sort(custs)
	a := store.Alert{ID: rule + ":lookalike:" + in.id, Rule: rule, CustomerID: custs[0], CustomerIds: custs,
		WindowStart: in.start, WindowEnd: in.end, EvidenceIds: ids, EvidenceTruncated: truncated,
		Reason: "constructed look-alike", Version: 1, Status: store.StatusOpen}
	return Case{ID: in.id, Typology: in.typology, Truth: Benign, Source: SourceLookalike, Alert: a,
		Moves: pick(moves, ids)}, true
}

func pick(moves map[string]store.EvidenceMovement, ids []string) []store.EvidenceMovement {
	out := make([]store.EvidenceMovement, 0, len(ids))
	for _, id := range ids {
		if m, ok := moves[id]; ok {
			out = append(out, m)
		}
	}
	slices.SortStableFunc(out, func(a, b store.EvidenceMovement) int { return a.OccurredAt.Compare(b.OccurredAt) })
	return out
}

// movements converts the synth transactions to the rows the triage prompt
// reads, keyed by id.
func movements(ds *synth.Dataset) (map[string]store.EvidenceMovement, error) {
	created := make(map[string]time.Time, len(ds.Payees))
	for _, p := range ds.Payees {
		t, err := time.Parse(time.RFC3339, p.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("payee %s: %w", p.ID, err)
		}
		created[p.ID] = t
	}
	out := make(map[string]store.EvidenceMovement, len(ds.Transactions))
	for _, t := range ds.Transactions {
		ts, err := time.Parse(time.RFC3339, t.Timestamp)
		if err != nil {
			return nil, fmt.Errorf("transaction %s: %w", t.ID, err)
		}
		m := store.EvidenceMovement{ID: t.ID, CustomerID: t.CustomerID, AmountMinor: t.AmountMinor,
			Currency: t.Currency, OccurredAt: ts.UTC(), Direction: store.Out, Channel: store.ChannelTransfer}
		if t.Direction == "in" {
			m.Direction = store.In
		}
		switch t.Channel {
		case "wps":
			m.Channel = store.ChannelPayroll
		case "card":
			m.Channel = store.ChannelCard
		}
		if t.CounterpartyIBAN != "" {
			m.CounterpartyRef = pgtype.Text{String: t.CounterpartyIBAN, Valid: true}
		}
		if t.PayeeID != "" {
			m.PayeeID = pgtype.Text{String: t.PayeeID, Valid: true}
			if c, ok := created[t.PayeeID]; ok {
				m.PayeeCreatedAt = pgtype.Timestamptz{Time: c.UTC(), Valid: true}
			}
		}
		out[t.ID] = m
	}
	return out, nil
}

func instances(labels []synth.Label) ([]*instance, error) {
	byID := map[string]*instance{}
	var out []*instance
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
			in = &instance{id: l.InstanceID, typology: l.Typology, suspicious: l.Suspicious,
				customers: map[string]bool{}, txs: map[string]bool{}, start: s.UTC(), end: e.UTC()}
			byID[l.InstanceID] = in
			out = append(out, in)
		}
		in.customers[l.CustomerID] = true
		if l.Entity == "transaction" {
			in.txs[l.EntityID] = true
		}
	}
	return out, nil
}
