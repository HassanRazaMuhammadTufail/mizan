package service

import (
	"context"
	"testing"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
)

// TestRepeatedPendingStatusOnUnknown: the rail's PDNG says it has the
// payment, also when it said so before and the payment has become unknown
// since (docs/design/payments.md, "pacs.002 handling").
func TestRepeatedPendingStatusOnUnknown(t *testing.T) {
	y := newSagaSystem(t)
	cid, acct := y.customer(t, true, 1000_00)
	r, err := y.client.CreateOutboundPayment(asCustomer(cid), outReq("pdng-again", cid, acct,
		y.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear), 100_00))
	if err != nil {
		t.Fatal(err)
	}
	p := r.GetPayment()
	pdng := func(want StatusResult) {
		t.Helper()
		got, err := y.svc.ApplyStatusReport(context.Background(), iso20022.StatusReport{OriginalUETR: p.GetUetr(),
			OriginalEndToEndID: p.GetEndToEndId(), Status: iso20022.StatusPDNG})
		if err != nil || got != want {
			t.Fatalf("PDNG: %q, %v; want %q", got, err, want)
		}
		if s := y.get(t, p.GetId()).GetState(); s != paymentsv1.PaymentState_PAYMENT_STATE_SENT {
			t.Fatalf("after PDNG (%s) the payment is %s, want sent", want, s)
		}
	}
	pdng(StatusApplied)
	y.recoverWith(t, ledgerOK) // no final status in time
	if s := y.get(t, p.GetId()).GetState(); s != paymentsv1.PaymentState_PAYMENT_STATE_UNKNOWN {
		t.Fatalf("%s, want unknown", s)
	}
	pdng(StatusDuplicate)
	pdng(StatusDuplicate)
}
