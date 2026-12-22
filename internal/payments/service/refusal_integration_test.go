package service

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// TestReleasedHoldIsNeverSent: a held payment is refused, the ledger
// releases its hold and the ledger's answer is lost, so the payment is still
// held. Then the refusal goes away. The next attempt must finish the void,
// asking neither customers nor the rail again: sent, the rail would settle
// a payment the customer can no longer be charged for. Before the refusal
// was recorded first (decision 67) that is what happened.
func TestReleasedHoldIsNeverSent(t *testing.T) {
	y := newSagaSystem(t)
	ctx := context.Background()
	const fund, amount = 1000_00, 100_00

	// heldPayment is a payment held and not sent, its attempt crashed.
	type payment struct {
		cid, acct, payee  uuid.UUID
		key, id, uetr, e2 string
	}
	heldPayment := func(t *testing.T) payment {
		t.Helper()
		var p payment
		p.cid, p.acct = y.customer(t, true, fund)
		p.payee = y.payee(t, p.cid, sqlcgen.PaymentsScreeningStatusClear)
		p.key = "refused-" + p.cid.String()
		point := "before_send"
		y.crashAt.Store(&point)
		_, err := y.client.CreateOutboundPayment(asCustomer(p.cid), outReq(p.key, p.cid, p.acct, p.payee, amount))
		y.crashAt.Store(nil)
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		p.id = y.onlyPayment(t, p.cid)
		g := y.get(t, p.id)
		p.uetr, p.e2 = g.GetUetr(), g.GetEndToEndId()
		return p
	}
	submissions := func(p payment) int {
		y.script.mu.Lock()
		defer y.script.mu.Unlock()
		return len(y.script.sent[p.e2])
	}
	// refusedNotVoided takes it to where the refusal is recorded and the
	// hold released, but the payment still held.
	refusedNotVoided := func(t *testing.T, p payment) {
		t.Helper()
		y.recoverWith(t, ledgerLost)
		if s, n := y.get(t, p.id).GetState(), y.ledgerTxns(t, p.id, "void"); s != paymentsv1.PaymentState_PAYMENT_STATE_HELD || n != 1 {
			t.Fatalf("setup: %s with %d voids, want held with its hold released", s, n)
		}
	}
	wantVoided := func(t *testing.T, p payment, reason string) {
		t.Helper()
		g := y.get(t, p.id)
		posted, pending := y.balances(t, p.acct)
		if g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_VOIDED || g.GetRejectReason() != reason ||
			y.ledgerTxns(t, p.id, "void") != 1 || y.ledgerTxns(t, p.id, "settle") != 0 || posted != fund || pending != 0 {
			t.Fatalf("%s (%s), %d voids, %d settles, balance %d, held %d; want voided (%s) once, nothing charged", g.GetState(),
				g.GetRejectReason(), y.ledgerTxns(t, p.id, "void"), y.ledgerTxns(t, p.id, "settle"), posted, pending, reason)
		}
	}
	originatorRefused := func(on bool) { y.originators.refuse.Store(on) }
	railRefuses := func(on bool) {
		y.script.set(railAccept)
		if on {
			y.script.set(railRefuse)
		}
	}
	byRecovery := func(t *testing.T, _ payment) { y.recoverWith(t, ledgerOK) }
	byRetry := func(t *testing.T, p payment) {
		t.Helper()
		if err := y.passLease(ctx); err != nil {
			t.Fatal(err)
		}
		r, err := y.client.CreateOutboundPayment(asCustomer(p.cid), outReq(p.key, p.cid, p.acct, p.payee, amount))
		if err != nil || r.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_VOIDED {
			t.Fatalf("retry: %v, %v; want the payment voided", r, err)
		}
	}
	for _, c := range []struct {
		name   string
		refuse func(on bool)
		reason string
		finish func(*testing.T, payment)
	}{
		{"the originator is refused, then allowed; recovery finishes", originatorRefused, "originator_customer_frozen", byRecovery},
		{"the originator is refused, then allowed; a retry finishes", originatorRefused, "originator_customer_frozen", byRetry},
		{"the rail refuses the message, then would accept it; recovery finishes", railRefuses, "rail_refused", byRecovery},
		{"the rail refuses the message, then would accept it; a retry finishes", railRefuses, "rail_refused", byRetry},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := heldPayment(t)
			c.refuse(true)
			refusedNotVoided(t, p)
			c.refuse(false)
			asked, sent := y.originators.calls.Load(), submissions(p)
			c.finish(t, p)
			wantVoided(t, p, c.reason)
			if y.originators.calls.Load() != asked || submissions(p) != sent || y.script.holds(p.uetr) {
				t.Errorf("customers or the rail was asked again about a refused payment")
			}
		})
	}

	id := db.Identity{Service: "payments", Actor: RecoveryActor}
	incidents := func(kind, pid string) int {
		n := 0
		for line := range strings.Lines(y.logs.String()) {
			if strings.Contains(line, `"incident":"`+kind+`"`) && strings.Contains(line, pid) {
				n++
			}
		}
		return n
	}

	t.Run("rail statuses for a refused payment: ACSC is an incident, none is applied", func(t *testing.T) {
		p := heldPayment(t)
		railRefuses(true)
		refusedNotVoided(t, p)
		railRefuses(false)
		for _, st := range []iso20022.TxStatus{iso20022.StatusPDNG, iso20022.StatusACSC, iso20022.StatusRJCT} {
			sr := iso20022.StatusReport{OriginalUETR: p.uetr, OriginalEndToEndID: p.e2, Status: st}
			want := StatusStale
			if st == iso20022.StatusACSC {
				want = StatusIncident
			}
			if st == iso20022.StatusRJCT {
				sr.ReasonCode = "AC04"
			}
			if got, err := y.svc.ApplyStatusReport(ctx, sr); err != nil || got != want {
				t.Errorf("%s: %q, %v; want %q", st, got, err, want)
			}
		}
		if n := incidents("acsc_after_refusal", p.id); n != 1 {
			t.Errorf("%d acsc_after_refusal incidents logged, want 1", n)
		}
		byRecovery(t, p)
		wantVoided(t, p, "rail_refused")
	})

	// The interleavings of two workers, step by step.
	read := func(t *testing.T, p payment) store.Payment {
		t.Helper()
		sp, err := y.store.GetPayment(ctx, id, uuid.MustParse(p.id))
		if err != nil {
			t.Fatal(err)
		}
		return sp
	}
	t.Run("a worker that sent a payment another one refused does not undo the refusal", func(t *testing.T) {
		p := heldPayment(t)
		stale := read(t, p)
		if _, err := y.store.RecordRefusal(ctx, id, stale.ID, "originator_customer_frozen"); err != nil {
			t.Fatal(err)
		}
		q, err := y.svc.move(ctx, id, stale, store.StateSent)
		if err != nil || q.State != store.StateVoided {
			t.Fatalf("%s, %v; want voided", q.State, err)
		}
		wantVoided(t, p, "originator_customer_frozen")
		if n := incidents("sent_after_refusal", p.id); n != 1 {
			t.Errorf("%d sent_after_refusal incidents logged, want 1", n)
		}
	})
	t.Run("two workers refuse it: one refusal, one release", func(t *testing.T) {
		p := heldPayment(t)
		stale := read(t, p)
		if _, err := y.store.RecordRefusal(ctx, id, stale.ID, "originator_customer_frozen"); err != nil {
			t.Fatal(err)
		}
		if q, err := y.svc.voidRefused(ctx, id, stale, "rail_refused"); err != nil || q.State != store.StateVoided {
			t.Fatalf("%s, %v; want voided", q.State, err)
		}
		wantVoided(t, p, "originator_customer_frozen")
	})
	t.Run("a rail status recorded first stands", func(t *testing.T) {
		for st, want := range map[store.RailStatus]store.PaymentState{store.RailPDNG: store.StateSent, store.RailACSC: store.StateSettled} {
			p := heldPayment(t)
			stale := read(t, p)
			if _, err := y.store.SetRailStatus(ctx, id, store.RailStatusUpdate{ID: stale.ID, State: store.StateHeld,
				RailStatus: sqlcgen.NullPaymentsRailStatus{PaymentsRailStatus: st, Valid: true}}); err != nil {
				t.Fatal(err)
			}
			q, err := y.svc.voidRefused(ctx, id, stale, "originator_customer_frozen")
			if err != nil || q.State != want || q.RefusedReason.Valid || y.ledgerTxns(t, p.id, "void") != 0 {
				t.Errorf("%s recorded first: %s, refused %v, %v; want %s", st, q.State, q.RefusedReason, err, want)
			}
		}
	})
}
