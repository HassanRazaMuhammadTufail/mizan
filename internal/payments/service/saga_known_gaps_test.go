package service

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
)

// Reproductions of defects that are known and not fixed. They fail today,
// so they are skipped; SAGA_KNOWN_GAPS=1 runs them.
func knownGap(t *testing.T, what string) {
	t.Helper()
	if os.Getenv("SAGA_KNOWN_GAPS") != "1" {
		t.Skip("KNOWN GAP, not fixed yet: " + what + " Run with SAGA_KNOWN_GAPS=1 to see it fail.")
	}
}

// TestReleasedHoldIsNeverSent: a held payment is refused, the ledger
// releases its hold, and the ledger's answer is lost, so the payment is
// still held. The next attempt must not send it: there is no hold left to
// settle. Today it does when the refusal has gone away meanwhile, the rail
// settles, and the customer is never charged.
func TestReleasedHoldIsNeverSent(t *testing.T) {
	knownGap(t, "a payment whose hold was released, but not recorded as voided, is sent to the rail.")
	y := newSagaSystem(t)
	ctx := context.Background()
	setStatus := func(t *testing.T, cid uuid.UUID, st string) {
		t.Helper()
		if _, err := y.cdb.Super.Exec(ctx, `BEGIN; SELECT set_config('mizan.service', 'customers', true), set_config('mizan.actor', 'system:test', true);
			UPDATE customers.customers SET status = '`+st+`' WHERE id = '`+cid.String()+`'; COMMIT`); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		crash         string // where the first attempt stops
		refuse, allow func(t *testing.T, cid uuid.UUID)
	}{
		"the originator is refused, then allowed": {"before_send",
			func(t *testing.T, cid uuid.UUID) { setStatus(t, cid, "suspended") },
			func(t *testing.T, cid uuid.UUID) { setStatus(t, cid, "active") }},
		"the rail refuses the message, then accepts it": {"before_send",
			func(*testing.T, uuid.UUID) { y.script.set(railRefuse) },
			func(*testing.T, uuid.UUID) { y.script.set(railAccept) }},
	} {
		t.Run(name, func(t *testing.T) {
			const fund, amount = 1000_00, 100_00
			cid, acct := y.customer(t, true, fund)
			payee := y.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
			recoverOnce := func(f ledgerFault) {
				t.Helper()
				if err := y.passLease(ctx); err != nil {
					t.Fatal(err)
				}
				y.ledgerFaults.fault.Store(&f)
				defer y.ledgerFaults.fault.Store(nil)
				if _, err := y.svc.RecoverStale(ctx); err != nil {
					t.Fatal(err)
				}
			}
			key := "gap-" + cid.String()
			y.crashAt.Store(&c.crash)
			_, err := y.client.CreateOutboundPayment(asCustomer(cid), outReq(key, cid, acct, payee, amount))
			y.crashAt.Store(nil)
			wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
			var id, uetr, e2e string
			if err := y.pdb.Super.QueryRow(ctx, `SELECT id::text, uetr, end_to_end_id FROM payments.payments WHERE customer_id = $1`, cid).
				Scan(&id, &uetr, &e2e); err != nil {
				t.Fatal(err)
			}

			c.refuse(t, cid)
			recoverOnce(ledgerLost)
			if p := y.get(t, id); p.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_HELD || y.ledgerTxns(t, id, "void") != 1 {
				t.Fatalf("setup: %s with %d voids, want held with its hold released", p.GetState(), y.ledgerTxns(t, id, "void"))
			}
			c.allow(t, cid)
			recoverOnce(ledgerOK)

			y.script.mu.Lock()
			atRail := y.script.has[uetr]
			y.script.mu.Unlock()
			p := y.get(t, id)
			if !atRail {
				if p.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_VOIDED {
					t.Fatalf("not sent, and %s; want voided", p.GetState())
				}
				return
			}
			// The harm: the rail settles it and Mizan cannot charge for it.
			_, serr := y.svc.ApplyStatusReport(ctx, iso20022.StatusReport{OriginalUETR: uetr, OriginalEndToEndID: e2e, Status: iso20022.StatusACSC})
			_, lerr := y.ledgerFaults.SettleHold(ctx, "system:test", ledgerclient.Resolve{PaymentID: uuid.MustParse(id),
				HoldID: uuid.MustParse(p.GetLedgerHoldId()), CounterpartyRef: p.GetCounterpartyIbanMasked()})
			for range 3 {
				recoverOnce(ledgerOK)
			}
			posted, pending := y.balances(t, acct)
			t.Errorf("sent to the rail with its hold released. The rail's ACSC: error %v. SettleHold answers %s (want for the harm: %s). "+
				"After three more recovery passes the payment is %s, %s, and the customer has %d posted, %d held of %d: charged %d of %d.",
				serr, ledgererr.Reason(lerr), ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_OPEN),
				y.get(t, id).GetState(), y.get(t, id).GetRailStatus(), posted, pending, fund, fund-posted, amount)
		})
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
