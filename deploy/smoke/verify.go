package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

// verify checks what the jobs make smoke ran wrote: eod's report for D,
// the Wakala profit eod accrued for D in the ledger, recon's report for D,
// and the statement.
func verify() error {
	st, err := readState()
	if err != nil {
		return err
	}
	if err := verifyEOD(st); err != nil {
		return err
	}
	if err := verifyWakala(st); err != nil {
		return err
	}
	if err := verifyRecon(st); err != nil {
		return err
	}
	return verifyStatement(st)
}

// eodReport is eod's JSON report (eod.Report, encoded without tags).
type eodReport struct {
	Date  string
	Steps []struct {
		Step, State, Outcome, Error string
	}
	Complete bool
	Blocked  []string
	NotBuilt []string
}

func verifyEOD(st *State) error {
	step("eod report for %s", st.BusinessDate)
	b, err := os.ReadFile(stateDir + "/eod.json")
	if err != nil {
		return err
	}
	var r eodReport
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("eod report: %w", err)
	}
	for _, s := range r.Steps {
		if demoMode && s.Step == "report" && s.Error == "" {
			s.Outcome = "the JSON report, written to bin/smoke/eod.json"
		}
		outf("%-10s %-7s %s%s\n", s.Step, s.State, s.Outcome, s.Error)
	}
	outf("complete=%t not built=%v blocked=%v\n", r.Complete, r.NotBuilt, r.Blocked)
	if !r.Complete || !strings.HasPrefix(r.Date, st.BusinessDate) {
		return fmt.Errorf("eod for %s is not complete (report date %s)", st.BusinessDate, r.Date)
	}
	// compose configures eod's reconcile step (#141), its product step and
	// its close (#158): each must have run, not reported NOT BUILT.
	for _, s := range r.NotBuilt {
		if s == "reconcile" || s == "product" {
			return fmt.Errorf("eod for %s did not run its %s step: it reports NOT BUILT", st.BusinessDate, s)
		}
	}
	return nil
}

// verifyRecon: the outbound payment and every inbound one are matched (rail,
// payments and ledger agree), the payment to an unknown IBAN is a returned
// pair with nothing in the ledger, and no break touches the run's money.
func verifyRecon(st *State) error {
	step("recon report for %s", st.BusinessDate)
	b, err := os.ReadFile(stateDir + "/recon.json")
	if err != nil {
		return err
	}
	var r recon.Report
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("recon report: %w", err)
	}
	outf("%s\n", r.Summary())
	if r.BusinessDate != st.BusinessDate {
		return fmt.Errorf("recon report is for %s, want %s", r.BusinessDate, st.BusinessDate)
	}
	mine := func(it recon.Item) bool {
		if it.UETR == st.OutboundUETR || it.UETR == st.Returned.UETR || slices.Contains(st.PaymentIDs, it.PaymentID) {
			return true
		}
		for _, t := range it.LedgerTxnIDs {
			if slices.Contains(st.LedgerTxns, t) {
				return true
			}
		}
		return false
	}
	var problems []error
	// What each of the run's rail payments must be matched at.
	want := map[string]int64{st.OutboundUETR: -st.OutboundMinor}
	for _, in := range st.Inbound {
		want[in.UETR] = in.Minor
	}
	rail, returned, others := len(want), false, 0
	for _, it := range r.Items {
		if !mine(it) {
			if recon.IsBreak(it.Type) {
				others++
			}
			continue
		}
		outf("%-22s uetr=%s payment=%s ledger=%v rail entries=%d rail net=%s ledger net=%s\n", it.Type, it.UETR,
			it.PaymentID, it.LedgerTxnIDs, it.RailEntries, aed(it.RailNetMinor), aed(it.LedgerNetMinor))
		switch {
		case it.Type == recon.TypeMatched && want[it.UETR] != 0:
			if it.RailNetMinor != want[it.UETR] || it.LedgerNetMinor != want[it.UETR] {
				problems = append(problems, fmt.Errorf("%s matched with rail net %s, ledger net %s, want %s",
					it.UETR, aed(it.RailNetMinor), aed(it.LedgerNetMinor), aed(want[it.UETR])))
			}
			delete(want, it.UETR)
		case it.Type == recon.TypeReturnedPair && it.UETR == st.Returned.UETR && len(it.LedgerTxnIDs) == 0 &&
			it.RailEntries == 2 && it.RailNetMinor == 0:
			returned = true
		default:
			problems = append(problems, fmt.Errorf("unexpected %s for this run's own money: uetr %s payment %s ledger %v",
				it.Type, it.UETR, it.PaymentID, it.LedgerTxnIDs))
		}
	}
	for uetr := range want {
		problems = append(problems, fmt.Errorf("the payment with uetr %s is not matched", uetr))
	}
	if !returned {
		problems = append(problems, fmt.Errorf("the payment to an unknown IBAN (uetr %s) is not a returned pair without a posting", st.Returned.UETR))
	}
	outf("this run's own money: %d of %d rail payments matched, the unknown IBAN's returned=%t; unexpected: %d; breaks not this run's: %d\n",
		rail-len(want), rail, returned, len(problems), others)
	return errors.Join(problems...)
}

func verifyStatement(st *State) error {
	name := fmt.Sprintf("%s-%s.json", st.StatementMonth, st.StatementAccount)
	step("statement %s", name)
	b, err := os.ReadFile("/statements/" + name) // #nosec G304 -- a month and a uuid from our own state file
	if err != nil {
		return err
	}
	var s statements.Statement
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("statement: %w", err)
	}
	if err := statements.Verify(&s); err != nil {
		return err
	}
	outf("account %s period %s..%s opening=%s closing=%s entries=%d hash=%s\n", s.Account.ID, s.Period.From, s.Period.To,
		aed(s.OpeningBalanceMinor), aed(s.ClosingBalanceMinor), len(s.Entries), s.ContentHash)
	if s.Account.ID != st.StatementAccount || s.Period.Month != st.StatementMonth {
		return fmt.Errorf("statement is for %s %s, want %s %s", s.Account.ID, s.Period.Month, st.StatementAccount, st.StatementMonth)
	}
	return nil
}
