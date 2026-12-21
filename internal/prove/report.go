package prove

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// Verdicts.
const (
	Pass = "PASS"
	Fail = "FAIL"
	Skip = "SKIP"
)

// Invariant names, as ADR-008 numbers them.
var invariantNames = map[string]string{
	"I1": "Every transaction nets to zero per currency, and so does the whole ledger",
	"I2": "Every stored balance equals the sum of its entries and the harness's own expected balance",
	"I3": "Every acknowledged request is in the ledger exactly once; a rejected or unanswered one at most once",
	"I4": "Replaying a key returns an identical response; the same key with a different body is refused",
	"I5": "Settled plus released never exceeds the hold; no hold stays open past its expiry plus the worker interval",
	"I6": "No limited account is ever below its limit, sampled during the run and at the end",
}

// InvariantResult is one invariant's verdict.
type InvariantResult struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// Checked counts the facts checked, Failed those that did not hold.
	Checked int64 `json:"checked"`
	Failed  int64 `json:"failed"`
	// Counts breaks Checked down by check.
	Counts map[string]int64 `json:"counts,omitempty"`
	// Skipped names checks that could not run (no auditor connection).
	Skipped         []string `json:"skipped,omitempty"`
	Counterexamples []string `json:"counterexamples,omitempty"`
}

// SelfCheck is the ledger's own verify_ledger(), run as the auditor role. It
// is a second opinion, reported apart from the harness's verdict.
type SelfCheck struct {
	Ran      bool     `json:"ran"`
	Problems int      `json:"problems"`
	Rows     []string `json:"rows,omitempty"`
	Note     string   `json:"note,omitempty"`
}

// RunReport is one run's result.
type RunReport struct {
	Name         string                      `json:"name"`
	Fault        string                      `json:"fault"`
	Seed         uint64                      `json:"seed"`
	Prefix       string                      `json:"prefix"`
	Workers      int                         `json:"workers"`
	Ops          int                         `json:"ops,omitempty"`
	LoadDuration string                      `json:"load_duration"`
	Duration     string                      `json:"duration"`
	Accounts     int                         `json:"accounts"`
	Operations   map[string]map[string]int64 `json:"operations"` // kind -> state -> n
	Scenarios    map[string]int64            `json:"scenarios"`
	// FaultsLanded counts what each fault actually did, for example how
	// many aborted calls had committed before the client gave up.
	FaultsLanded  map[string]int64  `json:"faults_landed"`
	Refusals      map[string]int64  `json:"refusals"`
	Invariants    []InvariantResult `json:"invariants"`
	LedgerSelf    SelfCheck         `json:"ledger_self_check"`
	Verdict       string            `json:"verdict"`
	FailedChecks  []string          `json:"failed_invariants,omitempty"`
	ExpiryBoundMS int64             `json:"hold_expiry_bound_ms"`
}

// ControlResult is a negative control's outcome: it is caught when every
// invariant it must break failed.
type ControlResult struct {
	Fault          string   `json:"fault"`
	MustFail       []string `json:"must_fail"`
	Failed         []string `json:"failed"`
	Caught         bool     `json:"caught"`
	RunVerdictNote string   `json:"note"`
}

// Report is the whole JSON file.
type Report struct {
	Harness   string            `json:"harness"`
	Commit    string            `json:"git_commit,omitempty"`
	Mode      string            `json:"mode"`
	Transport string            `json:"transport"`
	Images    map[string]string `json:"images,omitempty"`
	Machine   string            `json:"machine"`
	Seed      uint64            `json:"seed"`
	StartedAt string            `json:"started_at"`
	Duration  string            `json:"duration"`
	// Main is the real run; its verdict is the harness's verdict.
	Main *RunReport `json:"main"`
	// Controls are runs against a deliberately broken harness.
	Controls       []*RunReport    `json:"negative_control_runs,omitempty"`
	ControlResults []ControlResult `json:"negative_controls,omitempty"`
	// Gate is the phase 2 and 3 scenarios (customers, payments, rail).
	Gate            *GateReport `json:"gate_scenarios,omitempty"`
	Verdict         string      `json:"verdict"`
	VerdictExplains string      `json:"verdict_explains"`
}

// Finalise sets the report's verdict: PASS when the main run passed (all
// invariants and the ledger's self-check) and every control was caught.
// With mainIsControl the main run was itself broken on purpose and counts
// only as a control.
func (rep *Report) Finalise(mainIsControl bool) {
	ok := rep.Main != nil && (mainIsControl || rep.Main.Verdict == Pass)
	for _, c := range rep.ControlResults {
		ok = ok && c.Caught
	}
	if rep.Gate != nil {
		ok = ok && rep.Gate.Verdict == Pass
	}
	rep.Verdict = Fail
	if ok {
		rep.Verdict = Pass
	}
	rep.VerdictExplains = "PASS iff every invariant held in the main run, the ledger's own verify_ledger() found 0 problems, and every negative control made its invariants fail, and (when run) no phase 2 or 3 gate scenario failed and each of their negative controls was caught; a NOT BUILT scenario is listed, never counted as a pass"
}

// Control evaluates a fault run as a negative control.
func Control(run *RunReport) ControlResult {
	must := Controls[run.Fault]
	res := ControlResult{Fault: run.Fault, MustFail: must, Failed: run.FailedChecks, Caught: true}
	failed := map[string]bool{}
	for _, f := range run.FailedChecks {
		failed[f] = true
	}
	for _, m := range must {
		if !failed[m] {
			res.Caught = false
		}
	}
	if res.Caught {
		res.RunVerdictNote = "the broken harness was caught: " + strings.Join(must, ", ") + " failed as required"
	} else {
		res.RunVerdictNote = "NOT CAUGHT: " + strings.Join(must, ", ") + " should have failed"
	}
	return res
}

// WriteJSON writes the report to path.
func (rep *Report) WriteJSON(path string) error {
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	// 0644: it holds no secrets, and make prove writes it from a container
	// as root, so the CI runner's user must be able to read it.
	return os.WriteFile(path, append(b, '\n'), 0o644) //nolint:gosec // see above
}

// Summary writes the short human summary, generated from the report.
func (rep *Report) Summary(w io.Writer) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format+"\n", a...) }
	p("Mizan proof harness %s — %s, seed %d, %s", rep.Harness, rep.Mode, rep.Seed, rep.Duration)
	p("transport: %s", rep.Transport)
	if rep.Commit != "" {
		p("commit: %s", rep.Commit)
	}
	p("machine: %s (laptop/CI runner, not production)", rep.Machine)
	if rep.Main != nil {
		summariseRun(p, rep.Main)
	}
	for _, c := range rep.Controls {
		summariseRun(p, c)
	}
	if len(rep.ControlResults) > 0 {
		p("")
		p("negative controls:")
		for _, c := range rep.ControlResults {
			mark := "caught"
			if !c.Caught {
				mark = "NOT CAUGHT"
			}
			p("  %-22s must fail %-6s failed %-12s %s", c.Fault, strings.Join(c.MustFail, ","), strings.Join(c.Failed, ","), mark)
		}
	}
	if rep.Gate != nil {
		SummariseGate(p, rep.Gate)
	}
	p("")
	p("VERDICT: %s", rep.Verdict)
}

func summariseRun(p func(string, ...any), r *RunReport) {
	p("")
	p("== run %q fault=%s: %s (load %s, total %s, %d workers, %d accounts)", r.Name, r.Fault, r.Verdict, r.LoadDuration, r.Duration, r.Workers, r.Accounts)
	var sc []string
	for _, k := range sortedKeys(r.Scenarios) {
		sc = append(sc, fmt.Sprintf("%s=%d", k, r.Scenarios[k]))
	}
	p("scenarios: %s", strings.Join(sc, " "))
	var ops []string
	for _, k := range sortedKeys(r.Operations) {
		var parts []string
		for _, s := range sortedKeys(r.Operations[k]) {
			parts = append(parts, fmt.Sprintf("%s=%d", s, r.Operations[k][s]))
		}
		ops = append(ops, k+"("+strings.Join(parts, ",")+")")
	}
	p("operations: %s", strings.Join(ops, " "))
	var fl []string
	for _, k := range sortedKeys(r.FaultsLanded) {
		fl = append(fl, fmt.Sprintf("%s=%d", k, r.FaultsLanded[k]))
	}
	p("faults landed: %s", strings.Join(fl, " "))
	f := r.FaultsLanded
	p("stalls: calls.slower_than_2s=%d (not an injected fault: a liveness signal)", f["calls.slower_than_2s"])
	if f["conn_cut.sent"] > 0 {
		p("scenario 4, connection cut after the ledger answered: sent=%d cut_after_answer=%d committed_unseen (ledger side)=%d not_committed=%d, retries answered as replay=%d",
			f["conn_cut.sent"], f["conn_cut.cut_after_answer"], f["conn_cut.committed_unseen"], f["conn_cut.not_committed"], f["conn_cut.landed_unseen"])
	}
	if f["pg_commit_cut.commits_seen"] > 0 {
		p("scenario 4, ledger-to-Postgres COMMIT cut: commits=%d cuts=%d (Postgres had committed %d), INTERNAL answers retried=%d",
			f["pg_commit_cut.commits_seen"], f["pg_commit_cut.cuts"], f["pg_commit_cut.cut_after_commit_ok"], f["retries.internal_outcome_unknown"])
	}
	if f["ledger_kill.kills"] > 0 {
		p("scenario 5, ledger process SIGKILLed: kills=%d with_calls_in_flight=%d calls_in_flight=%d ops_in_flight=%d committed_unseen=%d max_outage_ms=%d",
			f["ledger_kill.kills"], f["ledger_kill.kills_with_calls_in_flight"], f["ledger_kill.calls_in_flight_at_kill"],
			f["ledger_kill.ops_in_flight_at_kill"], f["ledger_kill.in_flight_committed_unseen"], f["ledger_kill.max_outage_ms"])
	}
	var rf []string
	for _, k := range sortedKeys(r.Refusals) {
		rf = append(rf, fmt.Sprintf("%s=%d", k, r.Refusals[k]))
	}
	p("refusals: %s", strings.Join(rf, " "))
	for _, inv := range r.Invariants {
		var counts []string
		for _, k := range sortedKeys(inv.Counts) {
			counts = append(counts, fmt.Sprintf("%s=%d", k, inv.Counts[k]))
		}
		p("  %s %s  checked=%d failed=%d  [%s]", inv.ID, inv.Status, inv.Checked, inv.Failed, strings.Join(counts, " "))
		if len(inv.Skipped) > 0 {
			p("       skipped: %s", strings.Join(inv.Skipped, "; "))
		}
		for i, c := range inv.Counterexamples {
			if i == 3 {
				p("       ... %d more in the JSON report", len(inv.Counterexamples)-3)
				break
			}
			p("       e.g. %s", c)
		}
	}
	if r.LedgerSelf.Ran {
		p("  ledger self-check verify_ledger() as auditor: %d problems (second opinion, not the harness's verdict)", r.LedgerSelf.Problems)
	} else {
		p("  ledger self-check: not run (%s)", r.LedgerSelf.Note)
	}
}
