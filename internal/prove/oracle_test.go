package prove

import (
	"testing"
	"time"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
)

const (
	debit  = ledgerv1.EntrySide_ENTRY_SIDE_DEBIT
	credit = ledgerv1.EntrySide_ENTRY_SIDE_CREDIT
)

func newTestOracle() *Oracle {
	o := NewOracle()
	o.AddAccount(AccountModel{ID: "settle", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET})
	o.AddAccount(AccountModel{ID: "fees", Type: ledgerv1.AccountType_ACCOUNT_TYPE_REVENUE, Hot: true})
	o.AddAccount(AccountModel{ID: "a", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, Limited: true})
	o.AddAccount(AccountModel{ID: "b", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, Limited: true})
	return o
}

func ack(o *Oracle, ref, id string, replayed bool) {
	o.Sent(ref, ref)
	o.Acked(ref, ref, &ledgerv1.Transaction{Id: id, Replayed: replayed})
}

func TestExpectedCountsAcknowledgedOpsOnce(t *testing.T) {
	o := newTestOracle()
	o.Begin(Op{Ref: "f", Kind: OpFund, Legs: []Leg{{"settle", debit, 1000, "AED"}, {"a", credit, 1000, "AED"}}})
	ack(o, "f", "t1", false)
	o.Begin(Op{Ref: "x", Kind: OpTransfer, Legs: []Leg{{"a", debit, 310, "AED"}, {"b", credit, 300, "AED"}, {"fees", credit, 10, "AED"}}})
	ack(o, "x", "t2", false)
	ack(o, "x", "t2", true) // a replay moves nothing
	o.Begin(Op{Ref: "r", Kind: OpTransfer, Legs: []Leg{{"a", debit, 5000, "AED"}, {"b", credit, 5000, "AED"}}})
	o.Rejected("r", "INSUFFICIENT_FUNDS")
	o.Begin(Op{Ref: "u", Kind: OpTransfer, Legs: []Leg{{"a", debit, 1, "AED"}, {"b", credit, 1, "AED"}}})
	o.Unknown("u")

	got := o.Expected(time.Now(), func(ref string) bool { return ref == "u" })
	want := map[string]Balance{"settle": {Posted: 1000}, "fees": {Posted: 10}, "a": {Posted: 1000 - 310 - 1}, "b": {Posted: 301}}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: got %+v, want %+v", id, got[id], w)
		}
	}
	// Unknown and not in the ledger: not counted.
	if got := o.Expected(time.Now(), nil)["b"]; got.Posted != 300 {
		t.Errorf("unknown op counted without landing: %+v", got)
	}
}

func TestDoubleCountReplaysControlChangesExpectation(t *testing.T) {
	o := newTestOracle()
	o.DoubleCountReplays = true
	o.Begin(Op{Ref: "x", Kind: OpTransfer, Legs: []Leg{{"a", debit, 10, "AED"}, {"b", credit, 10, "AED"}}})
	ack(o, "x", "t", false)
	ack(o, "x", "t", true)
	if got := o.Expected(time.Now(), nil)["b"].Posted; got != 20 {
		t.Fatalf("control should count the replay again: got %d", got)
	}
}

func TestHoldOutcomes(t *testing.T) {
	o := newTestOracle()
	now := time.Now()
	hold := func(ref string, amount int64, exp time.Time) {
		o.Begin(Op{Ref: ref, Kind: OpHold, ExpiresAt: exp, Legs: []Leg{{"a", debit, amount, "AED"}, {"settle", credit, amount, "AED"}}})
		ack(o, ref, "t-"+ref, false)
	}
	hold("open", 100, now.Add(time.Hour))
	hold("expired", 200, now.Add(-time.Second))
	hold("partial", 300, now.Add(time.Hour))
	o.Begin(Op{Ref: "s", Kind: OpSettle, Hold: "partial", SettleAmount: 120})
	ack(o, "s", "t-s", false)
	hold("voided", 400, now.Add(time.Hour))
	o.Begin(Op{Ref: "v", Kind: OpVoid, Hold: "voided"})
	ack(o, "v", "t-v", false)
	o.Begin(Op{Ref: "p", Kind: OpSettle, Hold: "voided", Probe: true})
	o.Rejected("p", "HOLD_NOT_OPEN")

	got := o.Expected(now, nil)
	if want := (Balance{Posted: -120, Pending: 100}); got["a"] != want {
		t.Errorf("customer: got %+v, want %+v", got["a"], want)
	}
	// The settlement account is debit-normal; a credit hold is its outflow.
	if want := (Balance{Posted: -120, Pending: 100}); got["settle"] != want {
		t.Errorf("settlement: got %+v, want %+v", got["settle"], want)
	}
	outcomes := map[string]HoldOutcome{}
	for _, h := range o.Holds(now, nil) {
		outcomes[h.Ref] = h.Outcome
		if len(h.Resolutions) > 1 {
			t.Errorf("%s: refused probe counted as a resolution", h.Ref)
		}
	}
	want := map[string]HoldOutcome{"open": HoldOpen, "expired": HoldExpired, "partial": HoldSettled, "voided": HoldVoided}
	for k, w := range want {
		if outcomes[k] != w {
			t.Errorf("%s: got %s, want %s", k, outcomes[k], w)
		}
	}
}

func TestControlCaughtOnlyWhenRequiredInvariantFails(t *testing.T) {
	if c := Control(&RunReport{Fault: FaultSkipIdempotency, FailedChecks: []string{"I2", "I3"}}); !c.Caught {
		t.Error("I3 failed: should be caught")
	}
	if c := Control(&RunReport{Fault: FaultSkipIdempotency, FailedChecks: []string{"I2"}}); c.Caught {
		t.Error("I3 held: must not be caught")
	}
	if c := Control(&RunReport{Fault: FaultDoubleCountReplays}); c.Caught {
		t.Error("nothing failed: must not be caught")
	}
}
