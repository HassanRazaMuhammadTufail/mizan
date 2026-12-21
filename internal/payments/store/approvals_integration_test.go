package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
)

// TestApprovals drives the limit approvals of migration 00002 against the
// database: the limits, what counts towards them, serialisation per
// customer, and that an approval is decided once and never edited.
func TestApprovals(t *testing.T) {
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
		allow(t, st, p.ID)
		return p
	}
	limits := store.Limits{Single: 700, Daily: 1000, Monthly: 1500}

	t.Run("single, daily and monthly limits; rejected payments stop counting", func(t *testing.T) {
		cust := uuid.New()
		_, err := st.Approve(ctx, svc, newPayment(t, cust, 701).ID, limits)
		wantErr(t, err, store.ErrSingleLimit)

		a1 := newPayment(t, cust, 600)
		ap, err := st.Approve(ctx, svc, a1.ID, limits)
		if err != nil {
			t.Fatal(err)
		}
		dubai, _ := time.LoadLocation("Asia/Dubai")
		if ap.CustomerID != cust || ap.AmountMinor != 600 || ap.DayTotalBeforeMinor != 0 ||
			ap.BusinessDate.Format(time.DateOnly) != time.Now().In(dubai).Format(time.DateOnly) {
			t.Fatalf("approval %+v", ap)
		}
		a2 := newPayment(t, cust, 500)
		_, err = st.Approve(ctx, svc, a2.ID, limits)
		wantErr(t, err, store.ErrDailyLimit)
		if _, err := st.GetApproval(ctx, svc, a2.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a refused approval left a row: %v", err)
		}
		// Another customer's payments do not count.
		if _, err := st.Approve(ctx, svc, newPayment(t, uuid.New(), 600).ID, limits); err != nil {
			t.Fatal(err)
		}
		// The first payment is refused by the ledger: it no longer counts.
		if _, err := st.TransitionPayment(ctx, svc, store.Transition{ID: a1.ID, FromState: store.StateCreated,
			ToState: store.StateRejected, Reason: txt("insufficient_funds")}, nil); err != nil {
			t.Fatal(err)
		}
		ap2, err := st.Approve(ctx, svc, a2.ID, limits)
		if err != nil || ap2.DayTotalBeforeMinor != 0 {
			t.Fatalf("after rejection: %+v %v", ap2, err)
		}
		// With a wide daily limit, the month (1500) is what refuses:
		// 500 + 700 pass, one more 301 does not.
		wide := store.Limits{Single: 700, Daily: 5000, Monthly: 1500}
		if _, err := st.Approve(ctx, svc, newPayment(t, cust, 700).ID, wide); err != nil {
			t.Fatal(err)
		}
		_, err = st.Approve(ctx, svc, newPayment(t, cust, 301).ID, wide)
		wantErr(t, err, store.ErrMonthlyLimit)
	})

	t.Run("decided once: a repeat returns the approval; a final payment cannot be approved", func(t *testing.T) {
		cust := uuid.New()
		p := newPayment(t, cust, 100)
		a, err := st.Approve(ctx, svc, p.ID, limits)
		if err != nil {
			t.Fatal(err)
		}
		// A repeat with other limits returns the recorded decision.
		b, err := st.Approve(ctx, svc, p.ID, store.Limits{Single: 1, Daily: 1, Monthly: 1})
		if err != nil || b.ApprovedAt != a.ApprovedAt || b.SingleLimitMinor != 700 {
			t.Fatalf("repeat: %+v %v", b, err)
		}
		if _, err := st.TransitionPayment(ctx, svc, store.Transition{ID: p.ID, FromState: store.StateCreated,
			ToState: store.StateSettled, LedgerTxnID: id(uuid.New())}, nil); err != nil {
			t.Fatal(err)
		}
		if b, err := st.Approve(ctx, svc, p.ID, limits); err != nil || b.ApprovedAt != a.ApprovedAt {
			t.Fatalf("approve after settle: %v", err)
		}
		r := newPayment(t, cust, 100)
		if _, err := st.TransitionPayment(ctx, svc, store.Transition{ID: r.ID, FromState: store.StateCreated,
			ToState: store.StateRejected, Reason: txt("kyc_not_verified")}, nil); err != nil {
			t.Fatal(err)
		}
		_, err = st.Approve(ctx, svc, r.ID, limits)
		wantErr(t, err, store.ErrApprovalNotAllowed)
		_, err = st.Approve(ctx, svc, uuid.New(), limits)
		wantErr(t, err, store.ErrApprovalNotAllowed)
	})

	t.Run("concurrent payments of one customer never pass the daily limit together", func(t *testing.T) {
		cust := uuid.New()
		const n = 20
		ps := make([]store.Payment, n)
		for i := range ps {
			ps[i] = newPayment(t, cust, 100)
		}
		var ok, refused atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range ps {
			wg.Add(1)
			go func(p store.Payment) {
				defer wg.Done()
				<-start
				_, err := st.Approve(ctx, svc, p.ID, store.Limits{Single: 1000, Daily: 1000, Monthly: 100000})
				switch {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, store.ErrDailyLimit):
					refused.Add(1)
				default:
					t.Errorf("approve: %v", err)
				}
			}(ps[i])
		}
		close(start)
		wg.Wait()
		if ok.Load() != 10 || refused.Load() != 10 {
			t.Fatalf("approved %d, refused %d; want 10 and 10", ok.Load(), refused.Load())
		}
	})

	t.Run("approvals are append-only and the app supplies only the limits", func(t *testing.T) {
		p := newPayment(t, uuid.New(), 100)
		if _, err := st.Approve(ctx, svc, p.ID, limits); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payment_approvals SET daily_limit_minor = 1 WHERE payment_id = $1`, p.ID), "42501")
		wantCode(t, exec(ctx, d.App, `DELETE FROM payments.payment_approvals WHERE payment_id = $1`, p.ID), "42501")
		wantCode(t, asOwner(ctx, d.Super, `UPDATE payments.payment_approvals SET daily_limit_minor = 1 WHERE payment_id = $1`, p.ID), "MP004")
		wantCode(t, exec(ctx, d.App, `INSERT INTO payments.payment_approvals (payment_id, business_date, single_limit_minor,
			daily_limit_minor, monthly_limit_minor) VALUES ($1, '2000-01-01', 1, 1, 1)`, newPayment(t, uuid.New(), 1).ID), "42501")
		var n int
		if err := d.Reader.QueryRow(ctx, `SELECT count(*) FROM payments.payment_approvals`).Scan(&n); err != nil || n == 0 {
			t.Fatalf("reader: %d %v", n, err)
		}
	})
}
