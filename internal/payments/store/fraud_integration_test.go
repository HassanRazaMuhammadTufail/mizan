package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
)

// TestFraudDecisions drives migration 00005: a payment is decided once, no
// approval without an 'allow', a step-up answers only a step-up refusal of
// the same customer and is spent once, the record is append-only, and the
// rules' history reads.
func TestFraudDecisions(t *testing.T) {
	d := paymentstest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App, store.WithCounterpartyKey(paymentstest.RefKey))
	if err != nil {
		t.Fatal(err)
	}
	newPayment := func(t *testing.T, cust uuid.UUID, amount int64) store.Payment {
		t.Helper()
		p, err := st.CreatePayment(ctx, svc, store.NewPayment{ID: uuid.New(), Kind: store.KindInternal, AmountMinor: amount,
			Currency: "AED", CustomerID: id(cust), DebtorAccountID: id(uuid.New()), CreditorAccountID: id(uuid.New())})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	decide := func(p uuid.UUID, outcome string, stepUpFor uuid.UUID) (store.FraudDecision, error) {
		return st.RecordFraudDecision(ctx, svc, store.NewFraudDecision{PaymentID: p, Outcome: outcome,
			ReasonCodes: []string{"FRAUD_VELOCITY"}, Reasons: []byte(`[{"rule":"velocity","code":"FRAUD_VELOCITY"}]`),
			ConfigVersion: "abcdef012345", StepUpPaymentID: stepUpFor})
	}
	reject := func(t *testing.T, p uuid.UUID, reason string) {
		t.Helper()
		if _, err := st.TransitionPayment(ctx, svc, store.Transition{ID: p, FromState: store.StateCreated,
			ToState: store.StateRejected, Reason: txt(reason)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	limits := store.Limits{Single: 1000, Daily: 1000, Monthly: 1000}

	t.Run("decided once; approval needs allow", func(t *testing.T) {
		cust := uuid.New()
		p := newPayment(t, cust, 100)
		_, err := st.Approve(ctx, svc, p.ID, limits)
		wantErr(t, err, store.ErrFraudRule)
		first, err := decide(p.ID, store.FraudReview, uuid.Nil)
		if err != nil || first.Outcome != store.FraudReview || first.CustomerID != cust || first.Service != "payments" {
			t.Fatalf("%+v %v", first, err)
		}
		again, err := decide(p.ID, store.FraudAllow, uuid.Nil)
		if err != nil || again.Outcome != store.FraudReview || again.DecidedAt != first.DecidedAt {
			t.Fatalf("a second decision replaced the first: %+v %v", again, err)
		}
		_, err = st.Approve(ctx, svc, p.ID, limits)
		wantErr(t, err, store.ErrFraudRule)

		q := newPayment(t, cust, 100)
		if _, err := decide(q.ID, store.FraudAllow, uuid.Nil); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Approve(ctx, svc, q.ID, limits); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetFraudDecision(ctx, svc, q.ID)
		if err != nil || got.Outcome != store.FraudAllow || len(got.ReasonCodes) != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		// Only a created internal or outbound payment is decided.
		r := newPayment(t, cust, 100)
		reject(t, r.ID, "kyc_not_verified")
		_, err = decide(r.ID, store.FraudAllow, uuid.Nil)
		wantErr(t, err, store.ErrFraudRule)
	})

	t.Run("a step-up answers a step-up refusal of the same customer, once", func(t *testing.T) {
		cust := uuid.New()
		refused := newPayment(t, cust, 100)
		if _, err := decide(refused.ID, store.FraudStepUp, uuid.Nil); err != nil {
			t.Fatal(err)
		}
		// Not refused yet: no step-up can answer it.
		p := newPayment(t, cust, 100)
		_, err := decide(p.ID, store.FraudAllow, refused.ID)
		wantErr(t, err, store.ErrFraudRule)
		reject(t, refused.ID, "fraud_step_up_required")

		other := newPayment(t, uuid.New(), 100)
		_, err = decide(other.ID, store.FraudAllow, refused.ID)
		wantErr(t, err, store.ErrFraudRule)
		limitRefused := newPayment(t, cust, 100)
		reject(t, limitRefused.ID, "limit_exceeded_single")
		_, err = decide(p.ID, store.FraudAllow, limitRefused.ID)
		wantErr(t, err, store.ErrFraudRule)

		if _, err := decide(p.ID, store.FraudAllow, refused.ID); err != nil {
			t.Fatal(err)
		}
		q := newPayment(t, cust, 100)
		_, err = decide(q.ID, store.FraudAllow, refused.ID)
		wantErr(t, err, store.ErrStepUpSpent)
	})

	t.Run("bad rows and changes are refused", func(t *testing.T) {
		p := newPayment(t, uuid.New(), 100)
		_, err := st.RecordFraudDecision(ctx, svc, store.NewFraudDecision{PaymentID: p.ID, Outcome: store.FraudAllow,
			ReasonCodes: []string{"Omar Payee"}, Reasons: []byte("[]"), ConfigVersion: "abcdef012345"})
		wantErr(t, err, store.ErrInvalid)
		_, err = st.RecordFraudDecision(ctx, svc, store.NewFraudDecision{PaymentID: p.ID, Outcome: "maybe",
			Reasons: []byte("[]"), ConfigVersion: "abcdef012345"})
		wantErr(t, err, store.ErrInvalid)
		if _, err := decide(p.ID, store.FraudAllow, uuid.Nil); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE payments.fraud_decisions SET outcome = 'block' WHERE payment_id = $1`, p.ID), "42501")
		wantCode(t, exec(ctx, d.App, `DELETE FROM payments.fraud_decisions WHERE payment_id = $1`, p.ID), "42501")
		wantCode(t, asOwner(ctx, d.Super, `UPDATE payments.fraud_decisions SET outcome = 'block' WHERE payment_id = $1`, p.ID), "MP004")
		wantCode(t, asOwner(ctx, d.Super, `DELETE FROM payments.fraud_decisions WHERE payment_id = $1`, p.ID), "MP004")
		var n int
		if err := d.Reader.QueryRow(ctx, `SELECT count(*) FROM payments.fraud_decisions`).Scan(&n); err != nil || n == 0 {
			t.Fatalf("reader: %d %v", n, err)
		}
	})

	t.Run("history: the customer's payments, not rejected, in the window", func(t *testing.T) {
		cust := uuid.New()
		a := newPayment(t, cust, 100)
		b := newPayment(t, cust, 200)
		r := newPayment(t, cust, 300)
		reject(t, r.ID, "kyc_not_verified")
		newPayment(t, uuid.New(), 400)
		now := time.Now().Add(time.Minute)
		acts, err := st.ListFraudActivity(ctx, svc, cust, now.Add(-time.Hour), now, 10)
		if err != nil || len(acts) != 2 || acts[0].AmountMinor != 100 || acts[1].AmountMinor != 200 || !acts[0].Outbound {
			t.Fatalf("%+v %v", acts, err)
		}
		if acts, err := st.ListFraudActivity(ctx, svc, cust, now.Add(-time.Hour), now, 1); err != nil || len(acts) != 1 {
			t.Fatalf("not capped: %+v %v", acts, err)
		}
		// Before is exclusive: the payment being decided is not its own history.
		if acts, err := st.ListFraudActivity(ctx, svc, cust, now.Add(-time.Hour), b.CreatedAt.Time, 10); err != nil ||
			len(acts) != 1 || acts[0].At != a.CreatedAt.Time {
			t.Fatalf("%+v %v", acts, err)
		}
		last, ok, err := st.LastFraudActivity(ctx, svc, cust, now)
		if err != nil || !ok || !last.Equal(b.CreatedAt.Time) {
			t.Fatalf("last %v %v %v", last, ok, err)
		}
		if _, ok, err := st.LastFraudActivity(ctx, svc, uuid.New(), now); err != nil || ok {
			t.Fatalf("a customer with no payments has activity: %v %v", ok, err)
		}
	})
}
