package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// TestInboundRules checks migration 00004: the inbound decision is set
// once, money moves only after a matching screening, a pacs.004 is owed
// only for a rejected inbound payment and the rail's answer to it is
// final, and the decision columns cannot be touched on other kinds.
func TestInboundRules(t *testing.T) {
	d := paymentstest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App, store.WithCounterpartyKey(paymentstest.RefKey))
	if err != nil {
		t.Fatal(err)
	}
	sys := db.Identity{Service: "payments", Actor: "system:rail"}
	cust, acct := uuid.New(), uuid.New()
	clearSc := store.Screening{Status: sqlcgen.PaymentsScreeningStatusClear, ListVersion: "un-test"}
	potential := store.Screening{Status: sqlcgen.PaymentsScreeningStatusPotentialMatch, ListVersion: "un-test"}
	n := 0
	newInbound := func(t *testing.T) store.Payment {
		t.Helper()
		n++
		p, err := st.CreatePayment(ctx, sys, store.NewPayment{ID: uuid.New(), Kind: store.KindInbound, AmountMinor: 100,
			Currency: "AED", CounterpartyIban: txt(mustIBAN(t, "5555555555555555")), CounterpartyName: txt("Omar Test"),
			CounterpartyAgentBic: txt(testBIC), CreditorIban: txt(mustIBAN(t, "6666666666666666")),
			Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-r")})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	settle := func(p store.Payment) error {
		_, err := st.TransitionPayment(ctx, sys, store.Transition{ID: p.ID, FromState: store.StateCreated,
			ToState: store.StateSettled, LedgerTxnID: id(uuid.New())}, nil)
		return err
	}

	t.Run("inbound needs its creditor IBAN; others may not have one", func(t *testing.T) {
		_, err := st.CreatePayment(ctx, sys, store.NewPayment{ID: uuid.New(), Kind: store.KindInbound, AmountMinor: 1,
			Currency: "AED", CounterpartyIban: txt(mustIBAN(t, "5555555555555555")), CounterpartyName: txt("x"),
			CounterpartyAgentBic: txt(testBIC), Uetr: txt(mustUETR(t)), EndToEndID: txt("e")})
		wantErr(t, err, store.ErrInvalid)
		_, err = st.CreatePayment(ctx, sys, store.NewPayment{ID: uuid.New(), Kind: store.KindInternal, AmountMinor: 1,
			Currency: "AED", CustomerID: id(cust), DebtorAccountID: id(acct), CreditorAccountID: id(uuid.New()),
			CreditorIban: txt(mustIBAN(t, "6666666666666666"))})
		wantErr(t, err, store.ErrInvalid)
	})

	t.Run("credited only once screened clear; decision set once", func(t *testing.T) {
		p := newInbound(t)
		wantErr(t, settle(p), store.ErrInboundRule) // not screened
		if _, err := st.RecordInboundDecision(ctx, sys, p.ID, store.InboundDecision{CustomerID: cust, AccountID: acct,
			Screening: potential}); err != nil {
			t.Fatal(err)
		}
		wantErr(t, settle(p), store.ErrInboundRule)
		_, err := st.RecordInboundDecision(ctx, sys, p.ID, store.InboundDecision{CustomerID: cust, AccountID: acct, Screening: clearSc})
		wantErr(t, err, store.ErrStaleState)
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET screening_status = 'clear' WHERE id = $1`, p.ID), "MP008")
		// A potential match is held in suspense instead.
		_, err = st.TransitionPayment(ctx, sys, store.Transition{ID: p.ID, FromState: store.StateCreated,
			ToState: store.StateHeld}, nil)
		wantErr(t, err, store.ErrInvalid) // no suspense posting
		h, err := st.TransitionPayment(ctx, sys, store.Transition{ID: p.ID, FromState: store.StateCreated,
			ToState: store.StateHeld, LedgerSuspenseTxnID: id(uuid.New())}, nil)
		if err != nil || h.State != store.StateHeld {
			t.Fatalf("%v %v", h.State, err)
		}
		open, err := st.ListOpenPayments(ctx, sys, h.UpdatedAt.Time.Add(1e9), 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range open {
			if o.ID == h.ID {
				t.Fatal("recovery lists a payment waiting for compliance")
			}
		}

		c := newInbound(t)
		if _, err := st.RecordInboundDecision(ctx, sys, c.ID, store.InboundDecision{CustomerID: cust, AccountID: acct,
			Screening: clearSc}); err != nil {
			t.Fatal(err)
		}
		if err := settle(c); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a pacs.004 is owed only for a rejected inbound payment; the answer is final", func(t *testing.T) {
		p := newInbound(t)
		wantCode(t, exec(ctx, d.App, `INSERT INTO payments.inbound_returns (payment_id, reason_code) VALUES ($1, 'AC01')`, p.ID), "MP013")
		sc := store.Screening{Status: sqlcgen.PaymentsScreeningStatusConfirmedMatch, ListVersion: "un-test"}
		r, ret, err := st.RejectInbound(ctx, sys, p.ID, "sanctions_match", "RR04", &sc)
		if err != nil || r.State != store.StateRejected || ret.ReasonCode != "RR04" || ret.SentAt.Valid ||
			r.ScreeningStatus.PaymentsScreeningStatus != sqlcgen.PaymentsScreeningStatusConfirmedMatch {
			t.Fatalf("%+v %+v %v", r, ret, err)
		}
		_, _, err = st.RejectInbound(ctx, sys, p.ID, "sanctions_match", "RR04", nil)
		wantErr(t, err, store.ErrStaleState)
		due, err := st.ListDueInboundReturns(ctx, sys, ret.CreatedAt.Time.Add(1e9), 10)
		if err != nil || len(due) != 1 || due[0].PaymentID != p.ID {
			t.Fatalf("%v %v", due, err)
		}
		if _, err := st.MarkInboundReturn(ctx, sys, p.ID, 0); err != nil {
			t.Fatal(err)
		}
		_, err = st.MarkInboundReturn(ctx, sys, p.ID, 409)
		wantErr(t, err, store.ErrStaleState)
		wantCode(t, exec(ctx, d.App, `UPDATE payments.inbound_returns SET sent_at = NULL WHERE payment_id = $1`, p.ID), "MP008")
		wantCode(t, exec(ctx, d.App, `DELETE FROM payments.inbound_returns`), "42501")
		if due, _ := st.ListDueInboundReturns(ctx, sys, ret.CreatedAt.Time.Add(1e9), 10); len(due) != 0 {
			t.Fatalf("still due: %v", due)
		}
	})

	t.Run("the decision columns cannot change on other kinds", func(t *testing.T) {
		p, err := st.CreatePayment(ctx, sys, store.NewPayment{ID: uuid.New(), Kind: store.KindInternal, AmountMinor: 1,
			Currency: "AED", CustomerID: id(cust), DebtorAccountID: id(acct), CreditorAccountID: id(uuid.New())})
		if err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET customer_id = $2 WHERE id = $1`, p.ID, uuid.New()), "MP008")
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET creditor_account_id = $2 WHERE id = $1`, p.ID, pgtype.UUID{Bytes: uuid.New(), Valid: true}), "MP008")
	})

	t.Run("AddPayeeOnce: one transaction, replayed, a match deleted at once", func(t *testing.T) {
		api := db.Identity{Service: "api", Actor: "customer:" + cust.String()}
		c := store.Claim{KeyRef: store.KeyRef{ClientID: "app", Key: "payee-1"}, Operation: "add_payee", RequestHash: hash(1)}
		ok := func(store.Payee) (store.Response, error) { return store.Response{Body: []byte("ok")}, nil }
		np := store.NewPayee{ID: uuid.New(), CustomerID: cust, Iban: mustIBAN(t, "1111111111111111"), Name: "Omar Test", AgentBic: testBIC}
		b, p, err := st.AddPayeeOnce(ctx, api, c, np, clearSc, ok)
		if err != nil || b.Outcome != store.Claimed || b.Key.State != store.KeyCompleted ||
			p.ScreeningStatus != sqlcgen.PaymentsScreeningStatusClear {
			t.Fatalf("%+v %+v %v", b, p, err)
		}
		np2 := np
		np2.ID = uuid.New()
		b, _, err = st.AddPayeeOnce(ctx, api, c, np2, clearSc, ok)
		if err != nil || b.Outcome != store.Replay || string(b.Key.ResponseBody) != "ok" {
			t.Fatalf("%+v %v", b, err)
		}
		c2 := c
		c2.Key = "payee-2"
		_, _, err = st.AddPayeeOnce(ctx, api, c2, np2, clearSc, ok)
		wantErr(t, err, store.ErrDuplicatePayee)
		if _, err := st.Reclaim(ctx, api, c2.KeyRef, p.CreatedAt.Time.Add(1e12)); err == nil {
			t.Fatal("the refused attempt left its key behind")
		}
		c3 := c
		c3.Key = "payee-3"
		match := store.Screening{Status: sqlcgen.PaymentsScreeningStatusConfirmedMatch, ListVersion: "un-test"}
		refuse := func(store.Payee) (store.Response, error) { return store.Response{Code: 9, Body: []byte("no")}, nil }
		np3 := store.NewPayee{ID: uuid.New(), CustomerID: cust, Iban: mustIBAN(t, "2222222222222222"), Name: "Listed Person", AgentBic: testBIC}
		b, p, err = st.AddPayeeOnce(ctx, api, c3, np3, match, refuse)
		if err != nil || b.Key.State != store.KeyFailed || !p.DeletedAt.Valid {
			t.Fatalf("%+v %+v %v", b, p, err)
		}
		live, err := st.ListPayees(ctx, api, cust)
		if err != nil || len(live) != 1 {
			t.Fatalf("%v %v", live, err)
		}
	})
}
