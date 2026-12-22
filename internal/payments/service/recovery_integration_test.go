package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
)

// TestBlockedUnknownPaymentsDoNotStarveRecovery: recovery takes the
// recoveryBatch open payments that waited longest. An unknown payment whose
// originator is refused is looked at on every pass and never changes. Before
// decision 70 a batch of them stayed in front of every other payment, so a
// payment behind them was never recovered. Now a payment recovery looked at
// and left as it was goes to the back of the queue: the other customer's
// payment is recovered in the first pass or the next, and the blocked ones
// are still looked at, each logging its incident, when there is room.
func TestBlockedUnknownPaymentsDoNotStarveRecovery(t *testing.T) {
	y := newSagaSystem(t)
	ctx := context.Background()
	const blockedN = recoveryBatch + 20
	blocked, bacct := y.customer(t, true, 1000_00)
	bpayee := y.payee(t, blocked, sqlcgen.PaymentsScreeningStatusClear)
	y.script.set(railTimeoutLost)
	for i := range blockedN {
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

	state := func() string {
		t.Helper()
		var s string
		if err := y.pdb.Super.QueryRow(ctx, `SELECT state::text FROM payments.payments WHERE customer_id = $1`, cid).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	incidents := func() int {
		return strings.Count(y.logs.String(), `"incident":"resubmission_originator_refused"`)
	}
	for pass := 1; pass <= 2 && state() != "sent"; pass++ {
		before := incidents()
		if err := y.passLease(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := y.svc.RecoverStale(ctx); err != nil {
			t.Fatal(err)
		}
		// Every blocked payment the pass looked at still logs its incident.
		if got, want := incidents()-before, min(recoveryBatch, blockedN); pass == 1 && got != want {
			t.Errorf("pass 1 logged %d resubmission_originator_refused incidents, want %d", got, want)
		}
	}
	if s := state(); s != "sent" {
		t.Errorf("after 2 recovery passes behind %d blocked payments, another customer's payment is still %s", blockedN, s)
	}
	// The blocked payments are unchanged: unknown, the hold kept.
	var unknown int
	if err := y.pdb.Super.QueryRow(ctx, `SELECT count(*) FROM payments.payments WHERE customer_id = $1 AND state = 'unknown'`,
		blocked).Scan(&unknown); err != nil || unknown != blockedN {
		t.Errorf("%d of the %d blocked payments are still unknown (%v)", unknown, blockedN, err)
	}
}
