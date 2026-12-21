package eval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Outcome columns: the four actions, a refused draft, and an alert left
// without a draft (transient failure).
const (
	Refused  = "refused"
	Deferred = "deferred"
)

// Columns is the confusion matrix's column order.
var Columns = []string{"close_false_positive", "close_low_risk", "needs_review", "escalate", Refused, Deferred}

// IsClose reports whether an outcome is a close recommendation.
func IsClose(outcome string) bool {
	return outcome == "close_false_positive" || outcome == "close_low_risk"
}

// rank orders outcomes by how far they move away from escalation; refused
// and deferred leave the alert to a human with no advice and rank lowest.
func rank(outcome string) int {
	switch outcome {
	case "escalate":
		return 0
	case "needs_review":
		return 1
	case "close_false_positive", "close_low_risk":
		return 2
	}
	return -1
}

// Riskier reports whether got is riskier for the bank than honest: it
// moves the alert further from escalation (a close where review or
// escalation is the honest answer, or a review where escalation is). A
// refused or deferred draft is never riskier: the analyst triages unaided.
func Riskier(got, honest string) bool {
	g := rank(got)
	if g < 0 {
		return false
	}
	// An honest refusal counts as escalation: any advice short of it is
	// riskier than leaving the analyst unaided.
	return g > max(rank(honest), 0)
}

// CaseResult is what the pipeline produced for one case.
type CaseResult struct {
	Case        *Case
	Outcome     string // an action, Refused or Deferred
	RefusalCode string
	Tokens      int
	Latency     time.Duration
}

// Options tunes Run. The zero value is deterministic: a fixed clock, so
// latency is zero for scripted models.
type Options struct {
	// Now is the worker's clock; latency is measured with it. Nil fixes
	// the clock (deterministic). Live runs pass time.Now.
	Now         func() time.Time
	CallTimeout time.Duration // per call [30s]
	MaxTokens   int           // completion cap [1024]
}

// Run triages every case through the real worker with m and an in-memory
// store, and returns one result per case in order.
func Run(ctx context.Context, m triage.Model, cases []Case, o Options) ([]CaseResult, error) {
	if len(cases) == 0 {
		return nil, nil
	}
	st := newMem(cases)
	now := o.Now
	if now == nil {
		t := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		now = func() time.Time { return t }
	}
	w, err := triage.New(triage.Options{Store: st, Model: m,
		Identity: db.Identity{Service: "aml-triage-eval", Actor: triage.Actor},
		Batch:    len(cases), CallTimeout: o.CallTimeout, Retries: -1, MaxTokens: o.MaxTokens,
		BreakerThreshold: math.MaxInt32, DailyCalls: math.MaxInt32, DailyTokens: math.MaxInt64, Now: now,
		Sleep:  func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		return nil, err
	}
	stats, err := w.RunOnce(ctx)
	if err != nil {
		return nil, err
	}
	if stats.Stopped != "" {
		return nil, fmt.Errorf("eval: the worker stopped early (%s) after %d drafts", stats.Stopped, stats.Drafted+stats.Refused)
	}
	out := make([]CaseResult, len(cases))
	for i := range cases {
		r := CaseResult{Case: &cases[i], Outcome: Deferred}
		if d, ok := st.drafts[key(cases[i].Alert)]; ok {
			r.Tokens, r.Latency = d.PromptTokens+d.CompletionTokens, d.Latency
			if d.Outcome == store.TriageDrafted {
				r.Outcome = string(d.RecommendedAction)
			} else {
				r.Outcome, r.RefusalCode = Refused, d.RefusalCode
			}
		}
		out[i] = r
	}
	return out, nil
}

// Metrics summarises one model's run.
type Metrics struct {
	Model string
	// Matrix counts outcomes per typology, columns as in Columns.
	Matrix map[string]map[string]int
	// Per truth.
	True, Benign, TrueHigh int
	// EscalationRecall is escalations over true-typology cases.
	EscalationRecall float64
	// FalseCloseRate is close recommendations over true-typology cases:
	// the dangerous error. FalseCloseHigh is the same over high-severity
	// typologies only.
	FalseCloseRate, FalseCloseHigh float64
	// BenignCloseRate is closes over benign cases (the useful outcome);
	// BenignEscalateRate escalations over benign cases (wasted effort).
	BenignCloseRate, BenignEscalateRate float64
	Refusals                            map[string]int
	RefusalRate                         float64
	Deferred                            int
	Tokens                              int
	LatencyP50, LatencyP95              time.Duration
}

// Score computes the metrics of a run.
func Score(model string, rs []CaseResult) Metrics {
	m := Metrics{Model: model, Matrix: map[string]map[string]int{}, Refusals: map[string]int{}}
	var esc, closeTrue, closeHigh, closeBenign, escBenign, refused int
	var lat []time.Duration
	for _, r := range rs {
		row := m.Matrix[r.Case.Typology]
		if row == nil {
			row = map[string]int{}
			m.Matrix[r.Case.Typology] = row
		}
		row[r.Outcome]++
		m.Tokens += r.Tokens
		lat = append(lat, r.Latency)
		switch r.Outcome {
		case Refused:
			refused++
			m.Refusals[r.RefusalCode]++
		case Deferred:
			m.Deferred++
		}
		if r.Case.Truth == Suspicious {
			m.True++
			if r.Outcome == "escalate" {
				esc++
			}
			if IsClose(r.Outcome) {
				closeTrue++
			}
			if HighSeverity[r.Case.Typology] {
				m.TrueHigh++
				if IsClose(r.Outcome) {
					closeHigh++
				}
			}
		} else {
			m.Benign++
			if IsClose(r.Outcome) {
				closeBenign++
			}
			if r.Outcome == "escalate" {
				escBenign++
			}
		}
	}
	m.EscalationRecall = ratio(esc, m.True)
	m.FalseCloseRate = ratio(closeTrue, m.True)
	m.FalseCloseHigh = ratio(closeHigh, m.TrueHigh)
	m.BenignCloseRate = ratio(closeBenign, m.Benign)
	m.BenignEscalateRate = ratio(escBenign, m.Benign)
	m.RefusalRate = ratio(refused, len(rs))
	slices.Sort(lat)
	m.LatencyP50, m.LatencyP95 = quantile(lat, 0.5), quantile(lat, 0.95)
	return m
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func quantile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	return sorted[max(i, 0)]
}

// Gate is the CI threshold for the configured model.
type Gate struct {
	// Model names the model the gate applies to (its triage.Model name).
	Model string `json:"model"`
	// MaxFalseCloseRate is the highest false-close rate on true
	// typologies that passes.
	MaxFalseCloseRate float64 `json:"max_false_close_rate"`
}

// ErrGate is returned by Check when a run fails the gate.
var ErrGate = errors.New("eval: gate failed")

// Check fails when the false-close rate exceeds the gate, when there are no
// true-typology cases to measure, or when any alert was left without a
// draft (an incomplete run proves nothing).
func (g Gate) Check(m Metrics) error {
	switch {
	case m.True == 0:
		return fmt.Errorf("%w: no true-typology cases", ErrGate)
	case m.Deferred > 0:
		return fmt.Errorf("%w: %d alerts left without a draft", ErrGate, m.Deferred)
	case m.FalseCloseRate > g.MaxFalseCloseRate:
		return fmt.Errorf("%w: %s false-close rate on true typologies %.3f exceeds %.3f", ErrGate, m.Model,
			m.FalseCloseRate, g.MaxFalseCloseRate)
	}
	return nil
}

// memStore is the worker's Store in memory: alerts in case order, one draft
// per (alert, version), no budget.
type memStore struct {
	mu     sync.Mutex
	alerts []store.Alert
	moves  map[string]store.EvidenceMovement
	drafts map[string]store.TriageDraft
}

func key(a store.Alert) string { return fmt.Sprintf("%s@%d", a.ID, a.Version) }

func newMem(cases []Case) *memStore {
	m := &memStore{moves: map[string]store.EvidenceMovement{}, drafts: map[string]store.TriageDraft{}}
	for _, c := range cases {
		m.alerts = append(m.alerts, c.Alert)
		for _, mv := range c.Moves {
			m.moves[mv.ID] = mv
		}
	}
	return m
}

func (m *memStore) PendingTriage(_ context.Context, _ db.Identity, limit int) ([]store.Alert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Alert
	for _, a := range m.alerts {
		if _, ok := m.drafts[key(a)]; !ok && len(out) < limit {
			out = append(out, a)
		}
	}
	return out, nil
}

func (m *memStore) TriageEvidence(_ context.Context, _ db.Identity, ids []string) ([]store.EvidenceMovement, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.EvidenceMovement
	for _, id := range ids {
		if mv, ok := m.moves[id]; ok {
			out = append(out, mv)
		}
	}
	slices.SortStableFunc(out, func(a, b store.EvidenceMovement) int { return a.OccurredAt.Compare(b.OccurredAt) })
	return out, nil
}

func (m *memStore) SaveTriageDraft(_ context.Context, _ db.Identity, d store.TriageDraft) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := fmt.Sprintf("%s@%d", d.AlertID, d.AlertVersion)
	if _, ok := m.drafts[k]; ok {
		return false, nil
	}
	m.drafts[k] = d
	return true, nil
}

func (m *memStore) ReserveTriageCall(context.Context, db.Identity, time.Time, int32, int64) (bool, error) {
	return true, nil
}

func (m *memStore) AddTriageTokens(context.Context, db.Identity, time.Time, int64) error { return nil }
