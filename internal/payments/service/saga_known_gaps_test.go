package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Reproductions of defects that are known and not fixed. They fail today,
// so they are skipped; SAGA_KNOWN_GAPS=1 runs them.
func knownGap(t *testing.T, what string) {
	t.Helper()
	if os.Getenv("SAGA_KNOWN_GAPS") != "1" {
		t.Skip("KNOWN GAP, not fixed yet: " + what + " Run with SAGA_KNOWN_GAPS=1 to see it fail.")
	}
}

// TestReleasedHoldOfAChangedPayeeIsNeverSent: the payee's screening changes
// between the ledger's hold and recording it, so holdOutbound releases the
// hold and rejects the payment. If the ledger's answer to the release is
// lost the payment stays created and approved; once the payee is clear
// again the next attempt gets the same, released, hold back and sends it.
// The same shape as decision 67, in the step before held.
func TestReleasedHoldOfAChangedPayeeIsNeverSent(t *testing.T) {
	knownGap(t, "a payment whose hold was released because its payee changed is sent if the payee is cleared again.")
	y := newSagaSystem(t)
	ctx := context.Background()
	cid, acct := y.customer(t, true, 1000_00)
	payee := y.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
	screen := func(st sqlcgen.PaymentsScreeningStatus) {
		t.Helper()
		if _, err := y.store.RecordPayeeScreening(ctx, db.Identity{Service: "payments", Actor: "system:screening"}, payee, st, "test"); err != nil {
			t.Fatal(err)
		}
	}
	point := "after_hold"
	y.crashAt.Store(&point)
	_, err := y.client.CreateOutboundPayment(asCustomer(cid), outReq("payee-gap", cid, acct, payee, 100_00))
	y.crashAt.Store(nil)
	wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
	pid := y.onlyPayment(t, cid)

	screen(sqlcgen.PaymentsScreeningStatusPotentialMatch)
	y.recoverWith(t, ledgerVoidLost)
	if p := y.get(t, pid); p.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_CREATED || y.ledgerTxns(t, pid, "void") != 1 {
		t.Fatalf("setup: %s with %d voids, want created with its hold released", p.GetState(), y.ledgerTxns(t, pid, "void"))
	}
	screen(sqlcgen.PaymentsScreeningStatusClear)
	y.recoverWith(t, ledgerOK)
	if p := y.get(t, pid); y.script.holds(p.GetUetr()) {
		posted, pending := y.balances(t, acct)
		t.Errorf("at the rail with its hold released: %s, the customer has %d posted, %d held", p.GetState(), posted, pending)
	}
}

// TestBlockedUnknownPaymentsDoNotStarveRecovery: recovery takes the
// recoveryBatch payments unchanged longest. An unknown payment whose
// originator is refused is looked at on every pass and never changes, so a
// batch of them stays in front of every other payment.
func TestBlockedUnknownPaymentsDoNotStarveRecovery(t *testing.T) {
	knownGap(t, "recoveryBatch unknown payments that cannot be resubmitted keep recovery from every other payment.")
	y := newSagaSystem(t)
	ctx := context.Background()
	blocked, bacct := y.customer(t, true, 1000_00)
	bpayee := y.payee(t, blocked, sqlcgen.PaymentsScreeningStatusClear)
	y.script.set(railTimeoutLost)
	for i := range recoveryBatch {
		r, err := y.client.CreateOutboundPayment(asCustomer(blocked), outReq(fmt.Sprintf("starve-%d", i), blocked, bacct, bpayee, 1_00))
		if err != nil || r.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_UNKNOWN {
			t.Fatalf("%v %v", r, err)
		}
	}
	y.script.set(railAccept)
	y.suspend(t, blocked)

	cid, acct := y.customer(t, true, 1000_00)
	payee := y.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
	point := "before_send"
	y.crashAt.Store(&point)
	_, err := y.client.CreateOutboundPayment(asCustomer(cid), outReq("starved", cid, acct, payee, 1_00))
	y.crashAt.Store(nil)
	wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
	const passes = 5
	for range passes {
		if err := y.passLease(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := y.svc.RecoverStale(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var state string
	if err := y.pdb.Super.QueryRow(ctx, `SELECT state::text FROM payments.payments WHERE customer_id = $1`, cid).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "sent" {
		t.Errorf("after %d recovery passes behind %d blocked payments, another customer's payment is still %s", passes, recoveryBatch, state)
	}
}

// TestKnownRiskRefusedAfterACrashedSend records what happens today in the
// case accepted as decision 68 (issue #219): the process dies right after
// the send, and customers refuses the originator before recovery runs. The
// payment is voided although the rail has it, so when the rail settles, the
// bank has paid and the customer is not charged. The rail's ACSC is an
// incident, which detects the loss and does not prevent it. This test passes
// because the loss happens; whoever closes #219 changes it.
func TestKnownRiskRefusedAfterACrashedSend(t *testing.T) {
	y := newSagaSystem(t)
	const fund = 1000_00
	cid, acct := y.customer(t, true, fund)
	payee := y.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
	point := "after_send"
	y.crashAt.Store(&point)
	_, err := y.client.CreateOutboundPayment(asCustomer(cid), outReq("risk-219", cid, acct, payee, 100_00))
	y.crashAt.Store(nil)
	wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
	p := y.get(t, y.onlyPayment(t, cid))
	if p.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_HELD || !y.script.holds(p.GetUetr()) {
		t.Fatalf("setup: %s, at the rail: %v; want held and at the rail", p.GetState(), y.script.holds(p.GetUetr()))
	}
	y.originators.refuse.Store(true)
	y.recoverWith(t, ledgerOK)
	res, err := y.svc.ApplyStatusReport(context.Background(), iso20022.StatusReport{OriginalUETR: p.GetUetr(),
		OriginalEndToEndID: p.GetEndToEndId(), Status: iso20022.StatusACSC})
	if err != nil || res != StatusIncident || !strings.Contains(y.logs.String(), `"incident":"acsc_after_void"`) {
		t.Errorf("the rail's ACSC: %q, %v; want an incident, logged", res, err)
	}
	posted, pending := y.balances(t, acct)
	if s := y.get(t, p.GetId()).GetState(); s != paymentsv1.PaymentState_PAYMENT_STATE_VOIDED || posted != fund || pending != 0 {
		t.Errorf("%s, %d posted, %d held; today the payment is voided and the customer not charged (#219)", s, posted, pending)
	}
}
