package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var svc = db.Identity{Service: "payments", Actor: "customer:c1"}

const testBIC = "TESTAEAAXXX"

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	pe, ok := db.AsPgError(err)
	if !ok || pe.Code != code {
		t.Fatalf("got %v, want sqlstate %s", err, code)
	}
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func exec(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) error {
	return db.WithIdentity(ctx, pool, svc, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
}

// asOwner runs sql as mizan_payments_owner through the superuser pool.
func asOwner(ctx context.Context, super *pgxpool.Pool, sql string, args ...any) error {
	tx, err := super.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE mizan_payments_owner;
		SELECT set_config('mizan.service', 'payments', true), set_config('mizan.actor', 'system:test', true)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func mustIBAN(t *testing.T, account string) string {
	t.Helper()
	i, err := iban.New("AE", "033", account)
	if err != nil {
		t.Fatal(err)
	}
	return i.Electronic()
}

func mustUETR(t *testing.T) string {
	t.Helper()
	u, err := iso20022.NewUETR()
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func id(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: true} }

// allow records an 'allow' fraud decision for a created payment, which its
// approval needs (migration 00005).
func allow(t *testing.T, st *store.Store, paymentID uuid.UUID) {
	t.Helper()
	if _, err := st.RecordFraudDecision(context.Background(), svc, store.NewFraudDecision{PaymentID: paymentID,
		Outcome: store.FraudAllow, Reasons: []byte("[]"), ConfigVersion: "abcdef012345"}); err != nil {
		t.Fatal(err)
	}
}
func txt(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }
func rail(s sqlcgen.PaymentsRailStatus) sqlcgen.NullPaymentsRailStatus {
	return sqlcgen.NullPaymentsRailStatus{PaymentsRailStatus: s, Valid: true}
}
func hash(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestPaymentsSchema(t *testing.T) {
	d := paymentstest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App, store.WithCounterpartyKey(paymentstest.RefKey))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("down then up again", func(t *testing.T) {
		if _, err := d.Migrations.DownTo(ctx, 0); err != nil {
			t.Fatalf("down: %v", err)
		}
		var gone, canConnect bool
		if err := d.Super.QueryRow(ctx, `SELECT to_regnamespace('payments') IS NULL,
			has_database_privilege('mizan_payments_app', 'payments', 'CONNECT')`).Scan(&gone, &canConnect); err != nil {
			t.Fatal(err)
		}
		if !gone || canConnect {
			t.Fatalf("after down: schema gone %v, app CONNECT %v; want true, false", gone, canConnect)
		}
		if _, err := d.Migrations.Up(ctx); err != nil {
			t.Fatalf("up again: %v", err)
		}
		var owner string
		if err := d.Super.QueryRow(ctx, `SELECT nspowner::regrole::text FROM pg_namespace WHERE nspname = 'payments'`).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		if owner != "mizan_payments_owner" {
			t.Fatalf("schema owner %q", owner)
		}
	})

	t.Run("the migration refuses to run as anyone but the owner", func(t *testing.T) {
		b, err := os.ReadFile(filepath.Join(paymentstest.RepoRoot(t), migrationFile))
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		up := s[strings.Index(s, "-- +goose Up"):strings.Index(s, "-- +goose Down")]
		_, err = d.Super.Exec(ctx, up)
		if err == nil || !strings.Contains(err.Error(), "must run as mizan_payments_owner, not postgres") {
			t.Fatalf("superuser ran the migration: %v", err)
		}
	})

	t.Run("no identity, no write", func(t *testing.T) {
		_, err := d.App.Exec(ctx, `INSERT INTO payments.payees (id, customer_id, iban, name, agent_bic)
			VALUES ($1, $2, $3, 'X', $4)`, uuid.New(), uuid.New(), mustIBAN(t, "0000000000000009"), testBIC)
		wantCode(t, err, "MP003")
	})

	cust := uuid.New()
	acct := uuid.New()
	payeeIBAN := mustIBAN(t, "1234567890123456")
	var payee store.Payee

	t.Run("payees: added unscreened, masked, unique while live", func(t *testing.T) {
		var err error
		payee, err = st.AddPayee(ctx, svc, store.NewPayee{ID: uuid.New(), CustomerID: cust, Iban: payeeIBAN,
			Name: "Mariam Al Hashimi", AgentBic: testBIC})
		if err != nil {
			t.Fatal(err)
		}
		if payee.ScreeningStatus != sqlcgen.PaymentsScreeningStatusNotScreened || payee.CreatedService != "payments" ||
			payee.CreatedActor != "customer:c1" {
			t.Fatalf("payee %+v", payee)
		}
		if payee.IbanMasked.String != payeeIBAN[:4]+"****"+payeeIBAN[19:] || payee.NameMasked.String != "M*** A*** H***" {
			t.Fatalf("masked %q %q", payee.IbanMasked.String, payee.NameMasked.String)
		}
		_, err = st.AddPayee(ctx, svc, store.NewPayee{ID: uuid.New(), CustomerID: cust, Iban: payeeIBAN,
			Name: "Other", AgentBic: testBIC})
		wantErr(t, err, store.ErrDuplicatePayee)
		// Another customer may save the same IBAN.
		if _, err := st.AddPayee(ctx, svc, store.NewPayee{ID: uuid.New(), CustomerID: uuid.New(), Iban: payeeIBAN,
			Name: "Mariam", AgentBic: testBIC}); err != nil {
			t.Fatal(err)
		}
		bad := payeeIBAN[:2] + "00" + payeeIBAN[4:]
		_, err = st.AddPayee(ctx, svc, store.NewPayee{ID: uuid.New(), CustomerID: cust, Iban: bad,
			Name: "X", AgentBic: testBIC})
		wantErr(t, err, store.ErrInvalid)
		// created_at and screening are the database's, not the app's.
		wantCode(t, exec(ctx, d.App, `INSERT INTO payments.payees (id, customer_id, iban, name, agent_bic, created_at)
			VALUES ($1, $2, $3, 'X', $4, now() - interval '2 days')`, uuid.New(), cust, mustIBAN(t, "0000000000000001"), testBIC), "42501")
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payees SET created_at = created_at - interval '2 days'`), "42501")
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payees SET iban = iban`), "42501")
		list, err := st.ListPayees(ctx, svc, cust)
		if err != nil || len(list) != 1 {
			t.Fatalf("list %d %v", len(list), err)
		}
	})

	// newOutbound begins an idempotent outbound payment to payee.
	newOutbound := func(t *testing.T, key string) store.Payment {
		t.Helper()
		p := store.NewPayment{ID: uuid.New(), Kind: store.KindOutbound, AmountMinor: 10000, Currency: "AED",
			CustomerID: id(cust), DebtorAccountID: id(acct), PayeeID: id(payee.ID),
			Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-" + key)}
		b, err := st.Begin(ctx, svc, store.Claim{KeyRef: store.KeyRef{ClientID: "app-1", Key: key},
			Operation: "create_payment", RequestHash: hash(1)}, &p)
		if err != nil || b.Outcome != store.Claimed {
			t.Fatalf("begin %v %v", b.Outcome, err)
		}
		// An outbound payment is held only once approved (migration 00003),
		// and approved only once the fraud rules allowed it (00005).
		allow(t, st, b.Payment.ID)
		if _, err := st.Approve(ctx, svc, b.Payment.ID, store.Limits{Single: 1 << 40, Daily: 1 << 40, Monthly: 1 << 40}); err != nil {
			t.Fatal(err)
		}
		return b.Payment
	}
	move := func(p store.Payment, from, to sqlcgen.PaymentsPaymentState, set func(*store.Transition)) (store.Payment, error) {
		tr := store.Transition{ID: p.ID, FromState: from, ToState: to}
		if set != nil {
			set(&tr)
		}
		return st.TransitionPayment(ctx, svc, tr, nil)
	}

	t.Run("outbound: held only once approved (00003)", func(t *testing.T) {
		// Screened clear directly, so the audit log keeps the actions the
		// audit subtest expects.
		if _, err := d.Super.Exec(ctx, `UPDATE payments.payees SET screening_status = 'clear', screened_at = now(),
			screening_list_version = 'test' WHERE id = $1`, payee.ID); err != nil {
			t.Fatal(err)
		}
		np := store.NewPayment{ID: uuid.New(), Kind: store.KindOutbound, AmountMinor: 10000, Currency: "AED",
			CustomerID: id(cust), DebtorAccountID: id(acct), PayeeID: id(payee.ID),
			Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-unapproved")}
		p, err := st.CreatePayment(ctx, svc, np)
		if err != nil {
			t.Fatal(err)
		}
		_, err = move(p, store.StateCreated, store.StateHeld, func(tr *store.Transition) { tr.LedgerHoldID = id(uuid.New()) })
		wantErr(t, err, store.ErrApprovalNotAllowed)
		if _, err := move(p, store.StateCreated, store.StateRejected, func(tr *store.Transition) { tr.Reason = txt("test") }); err != nil {
			t.Fatal(err)
		}
		// Back to unscreened for the next subtest's checks.
		if _, err := d.Super.Exec(ctx, `UPDATE payments.payees SET screening_status = 'not_screened', screened_at = NULL,
			screening_list_version = NULL WHERE id = $1`, payee.ID); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("outbound: counterparty copied from the payee; screened before the hold; unknown keeps the hold", func(t *testing.T) {
		p := newOutbound(t, "out-1")
		if p.CounterpartyIban.String != payeeIBAN || p.CounterpartyName.String != "Mariam Al Hashimi" ||
			p.State != store.StateCreated || p.CounterpartyIbanMasked.String != payee.IbanMasked.String {
			t.Fatalf("payment %+v", p)
		}
		hold := uuid.New()
		_, err := move(p, store.StateCreated, store.StateHeld, func(tr *store.Transition) { tr.LedgerHoldID = id(hold) })
		wantErr(t, err, store.ErrPayeeNotUsable)
		if _, err := st.RecordPayeeScreening(ctx, svc, payee.ID, sqlcgen.PaymentsScreeningStatusClear, "un-2026-12-01"); err != nil {
			t.Fatal(err)
		}
		_, err = move(p, store.StateCreated, store.StateHeld, nil)
		wantErr(t, err, store.ErrInvalid) // held needs the hold id
		if p, err = move(p, store.StateCreated, store.StateHeld, func(tr *store.Transition) { tr.LedgerHoldID = id(hold) }); err != nil {
			t.Fatal(err)
		}
		_, err = move(p, store.StateCreated, store.StateHeld, nil)
		wantErr(t, err, store.ErrStaleState)
		if p, err = move(p, store.StateHeld, store.StateUnknown, nil); err != nil {
			t.Fatal(err)
		}
		// Unknown: nothing but the rail's own answer releases the hold.
		_, err = move(p, store.StateUnknown, store.StateVoided, func(tr *store.Transition) {
			tr.LedgerVoidID = id(uuid.New())
			tr.Reason = txt("timeout")
		})
		wantErr(t, err, store.ErrTransitionNotAllowed)
		_, err = move(p, store.StateUnknown, store.StateSettled, func(tr *store.Transition) { tr.LedgerTxnID = id(uuid.New()) })
		wantErr(t, err, store.ErrInvalid) // settled needs ACSC
		settle := uuid.New()
		if p, err = move(p, store.StateUnknown, store.StateSettled, func(tr *store.Transition) {
			tr.LedgerTxnID = id(settle)
			tr.RailStatus = rail(sqlcgen.PaymentsRailStatusACSC)
		}); err != nil {
			t.Fatal(err)
		}
		if p.LedgerTxnID.Bytes != settle || p.LedgerHoldID.Bytes != hold {
			t.Fatalf("references %v %v", p.LedgerTxnID, p.LedgerHoldID)
		}
	})

	t.Run("set-once references and final rail status", func(t *testing.T) {
		var pid uuid.UUID
		if err := d.App.QueryRow(ctx, `SELECT id FROM payments.payments WHERE end_to_end_id = 'E2E-out-1'`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET ledger_txn_id = $2 WHERE id = $1`, pid, uuid.New()), "MP008")
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET rail_status = 'RJCT', rail_reason_code = 'AC04' WHERE id = $1`, pid), "MP008")
		evs, err := st.PaymentEvents(ctx, svc, pid)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range evs {
			got = append(got, string(e.ToState))
		}
		if strings.Join(got, ",") != "created,held,unknown,settled" || evs[3].RailStatus.PaymentsRailStatus != "ACSC" ||
			evs[0].Actor != "customer:c1" {
			t.Fatalf("events %v", got)
		}
	})

	t.Run("outbound RJCT voids the hold; void is final", func(t *testing.T) {
		p := newOutbound(t, "out-2")
		p, err := move(p, store.StateCreated, store.StateHeld, func(tr *store.Transition) { tr.LedgerHoldID = id(uuid.New()) })
		if err != nil {
			t.Fatal(err)
		}
		if p, err = move(p, store.StateHeld, store.StateSent, nil); err != nil {
			t.Fatal(err)
		}
		if _, err = st.SetRailStatus(ctx, svc, sqlcgen.SetRailStatusParams{ID: p.ID, State: store.StateSent,
			RailStatus: rail(sqlcgen.PaymentsRailStatusPDNG)}); err != nil {
			t.Fatal(err)
		}
		_, err = move(p, store.StateSent, store.StateVoided, func(tr *store.Transition) {
			tr.LedgerVoidID = id(uuid.New())
			tr.RailStatus = rail(sqlcgen.PaymentsRailStatusRJCT)
			tr.Reason = txt("rail_rejected")
		})
		wantErr(t, err, store.ErrInvalid) // RJCT needs its reason code
		if p, err = move(p, store.StateSent, store.StateVoided, func(tr *store.Transition) {
			tr.LedgerVoidID = id(uuid.New())
			tr.RailStatus = rail(sqlcgen.PaymentsRailStatusRJCT)
			tr.RailReasonCode = txt("AC04")
			tr.Reason = txt("rail_rejected")
		}); err != nil {
			t.Fatal(err)
		}
		_, err = move(p, store.StateVoided, store.StateSettled, func(tr *store.Transition) { tr.LedgerTxnID = id(uuid.New()) })
		wantErr(t, err, store.ErrTransitionNotAllowed)
	})

	t.Run("a held payment's refusal is recorded before it is voided, and only voids it (00007)", func(t *testing.T) {
		held := func(name string) store.Payment {
			p, err := move(newOutbound(t, name), store.StateCreated, store.StateHeld,
				func(tr *store.Transition) { tr.LedgerHoldID = id(uuid.New()) })
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		void := func(reason string) func(*store.Transition) {
			return func(tr *store.Transition) { tr.LedgerVoidID, tr.Reason = id(uuid.New()), txt(reason) }
		}
		p := held("refused-1")
		_, err := move(p, store.StateHeld, store.StateVoided, void("rail_refused"))
		wantErr(t, err, store.ErrRefusalRule) // not recorded yet
		if p, err = st.RecordRefusal(ctx, svc, p.ID, "rail_refused"); err != nil || p.State != store.StateHeld || p.Reason.Valid {
			t.Fatalf("%+v, %v", p, err)
		}
		_, err = st.RecordRefusal(ctx, svc, p.ID, "originator_customer_frozen")
		wantErr(t, err, store.ErrStaleState)
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET refused_reason = 'other' WHERE id = $1`, p.ID), "MP008")
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET refused_reason = NULL WHERE id = $1`, p.ID), "MP008")
		for _, to := range []store.PaymentState{store.StateSent, store.StateUnknown} {
			_, err = move(p, store.StateHeld, to, nil)
			wantErr(t, err, store.ErrRefusalRule)
		}
		_, err = move(p, store.StateHeld, store.StateSettled, func(tr *store.Transition) {
			tr.LedgerTxnID, tr.RailStatus = id(uuid.New()), rail(sqlcgen.PaymentsRailStatusACSC)
		})
		wantErr(t, err, store.ErrRefusalRule)
		_, err = st.SetRailStatus(ctx, svc, sqlcgen.SetRailStatusParams{ID: p.ID, State: store.StateHeld, RailStatus: rail(sqlcgen.PaymentsRailStatusACSC)})
		wantErr(t, err, store.ErrStaleState)
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET rail_status = 'ACSC' WHERE id = $1`, p.ID), "MP015")
		_, err = move(p, store.StateHeld, store.StateVoided, void("another_reason"))
		wantErr(t, err, store.ErrRefusalRule)
		if _, err = move(p, store.StateHeld, store.StateVoided, void("rail_refused")); err != nil {
			t.Fatal(err)
		}

		// The rail's status came first: no refusal; its RJCT voids as before.
		p = held("refused-2")
		if p, err = st.SetRailStatus(ctx, svc, sqlcgen.SetRailStatusParams{ID: p.ID, State: store.StateHeld,
			RailStatus: rail(sqlcgen.PaymentsRailStatusRJCT), RailReasonCode: txt("AC04")}); err != nil {
			t.Fatal(err)
		}
		_, err = st.RecordRefusal(ctx, svc, p.ID, "rail_refused")
		wantErr(t, err, store.ErrStaleState)
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET refused_reason = 'rail_refused' WHERE id = $1`, p.ID), "MP015")
		if _, err = move(p, store.StateHeld, store.StateVoided, void("rail_rejected")); err != nil {
			t.Fatal(err)
		}
		// Only a held payment is refused this way.
		p = newOutbound(t, "refused-3")
		_, err = st.RecordRefusal(ctx, svc, p.ID, "rail_refused")
		wantErr(t, err, store.ErrStaleState)
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET refused_reason = 'rail_refused' WHERE id = $1`, p.ID), "MP015")
	})

	t.Run("recovery's queue: a payment looked at goes to the back, and nothing else changes (00009)", func(t *testing.T) {
		a, b := newOutbound(t, "queue-1"), newOutbound(t, "queue-2")
		order := func() (ia, ib int) {
			t.Helper()
			open, err := st.ListOpenPayments(ctx, svc, time.Now().Add(time.Hour), 10000)
			if err != nil {
				t.Fatal(err)
			}
			ia, ib = -1, -1
			for i, p := range open {
				switch p.ID {
				case a.ID:
					ia = i
				case b.ID:
					ib = i
				}
			}
			if ia < 0 || ib < 0 {
				t.Fatalf("not listed: %d, %d", ia, ib)
			}
			return ia, ib
		}
		if ia, ib := order(); ia > ib {
			t.Fatalf("the older payment is listed after the newer: %d, %d", ia, ib)
		}
		events := func() int {
			t.Helper()
			evs, err := st.PaymentEvents(ctx, svc, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			return len(evs)
		}
		before := events()
		if err := st.MarkRecoveryAttempt(ctx, svc, a); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetPayment(ctx, svc, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !got.UpdatedAt.Time.Equal(a.UpdatedAt.Time) || !got.RecoveryAttemptedAt.Valid || events() != before {
			t.Fatalf("updated_at %v (was %v), attempted %v, %d events (was %d): want the change time kept and no event",
				got.UpdatedAt.Time, a.UpdatedAt.Time, got.RecoveryAttemptedAt, events(), before)
		}
		if ia, ib := order(); ia < ib {
			t.Fatalf("the payment looked at is still listed before the other: %d, %d", ia, ib)
		}
		// Changed since recovery read it: no record (the change moved it).
		if _, err := move(b, store.StateCreated, store.StateRejected, func(tr *store.Transition) { tr.Reason = txt("test") }); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkRecoveryAttempt(ctx, svc, b); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetPayment(ctx, svc, b.ID); err != nil || got.RecoveryAttemptedAt.Valid {
			t.Fatalf("a rejected payment got a recovery attempt: %v, %v", got.RecoveryAttemptedAt, err)
		}
		// The record changes nothing else, and only on an open payment.
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET recovery_attempted_at = now(), reason = 'x' WHERE id = $1`, a.ID), "MP016")
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET recovery_attempted_at = NULL WHERE id = $1`, a.ID), "MP016")
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET recovery_attempted_at = now(), state = 'rejected', reason = 'x' WHERE id = $1`, a.ID), "MP016")
		// The database sets the time.
		if err := exec(ctx, d.App, `UPDATE payments.payments SET recovery_attempted_at = '2000-01-01' WHERE id = $1`, a.ID); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetPayment(ctx, svc, a.ID); err != nil || got.RecoveryAttemptedAt.Time.Year() == 2000 {
			t.Fatalf("attempted %v, %v: want the database's time", got.RecoveryAttemptedAt, err)
		}
		// The work list can be read from the index, in its order (on a table
		// this small the planner picks a bitmap scan and a sort unless told not
		// to).
		var plan strings.Builder
		tx, err := d.Super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off`); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(ctx, `EXPLAIN SELECT * FROM payments.payments
			WHERE state IN ('created', 'held', 'sent', 'unknown') AND updated_at < now()
			  AND NOT (kind = 'inbound' AND state = 'held')
			ORDER BY greatest(updated_at, recovery_attempted_at), id LIMIT 100`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if p := plan.String(); !strings.Contains(p, "Index Scan using payments_recovery_queue") || strings.Contains(p, "Sort") {
			t.Fatalf("the work list does not come from payments_recovery_queue in order:\n%s", p)
		}
	})

	t.Run("transition table", func(t *testing.T) {
		rows, err := d.App.Query(ctx, `SELECT kind || ':' || from_state || '>' || to_state FROM payments.payment_transitions`)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(got)
		want := []string{
			"inbound:created>held", "inbound:created>rejected", "inbound:created>settled", "inbound:settled>returned",
			"internal:created>rejected", "internal:created>settled",
			"outbound:created>held", "outbound:created>rejected", "outbound:held>sent", "outbound:held>settled",
			"outbound:held>unknown", "outbound:held>voided", "outbound:sent>settled", "outbound:sent>unknown",
			"outbound:sent>voided", "outbound:settled>returned", "outbound:unknown>sent", "outbound:unknown>settled",
			"outbound:unknown>voided",
			"return:created>rejected", "return:created>settled",
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("transitions\n got %v\nwant %v", got, want)
		}
		wantCode(t, exec(ctx, d.App, `INSERT INTO payments.payment_transitions VALUES ('outbound', 'unknown', 'rejected')`), "42501")

		// Refusals: a state outside the kind's table, and a final state.
		other := uuid.New()
		p := store.NewPayment{ID: uuid.New(), Kind: store.KindInternal, AmountMinor: 500, Currency: "AED",
			CustomerID: id(cust), DebtorAccountID: id(acct), CreditorAccountID: id(other)}
		ip, err := st.CreatePayment(ctx, svc, p)
		if err != nil {
			t.Fatal(err)
		}
		_, err = move(ip, store.StateCreated, store.StateHeld, func(tr *store.Transition) { tr.LedgerHoldID = id(uuid.New()) })
		wantErr(t, err, store.ErrTransitionNotAllowed)
		_, err = move(ip, store.StateCreated, store.StateRejected, nil)
		wantErr(t, err, store.ErrInvalid) // a reason code is required
		if ip, err = move(ip, store.StateCreated, store.StateRejected, func(tr *store.Transition) { tr.Reason = txt("limit_exceeded") }); err != nil {
			t.Fatal(err)
		}
		_, err = move(ip, store.StateRejected, store.StateSettled, func(tr *store.Transition) { tr.LedgerTxnID = id(uuid.New()) })
		wantErr(t, err, store.ErrTransitionNotAllowed)
		// A payment starts created, and the app cannot pick another state.
		wantCode(t, exec(ctx, d.App, `INSERT INTO payments.payments (id, kind, state, amount_minor, currency)
			VALUES ($1, 'internal', 'settled', 1, 'AED')`, uuid.New()), "42501")
		wantCode(t, asOwner(ctx, d.Super, `INSERT INTO payments.payments (id, kind, state, amount_minor, currency, customer_id,
			debtor_account_id, creditor_account_id) VALUES ($1, 'internal', 'settled', 1, 'AED', $2, $3, $4)`,
			uuid.New(), cust, acct, other), "MP001")
		// Shape: an internal transfer to the same account.
		_, err = st.CreatePayment(ctx, svc, store.NewPayment{ID: uuid.New(), Kind: store.KindInternal, AmountMinor: 1,
			Currency: "AED", CustomerID: id(cust), DebtorAccountID: id(acct), CreditorAccountID: id(acct)})
		wantErr(t, err, store.ErrInvalid)
		// An outbound payment to another customer's payee.
		_, err = st.CreatePayment(ctx, svc, store.NewPayment{ID: uuid.New(), Kind: store.KindOutbound, AmountMinor: 1,
			Currency: "AED", CustomerID: id(uuid.New()), DebtorAccountID: id(acct), PayeeID: id(payee.ID),
			Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-x")})
		wantErr(t, err, store.ErrPayeeNotUsable)
	})

	var inbound store.Payment
	t.Run("UETR is unique: an inbound pacs.008 is credited once", func(t *testing.T) {
		u := mustUETR(t)
		in := store.NewPayment{ID: uuid.New(), Kind: store.KindInbound, AmountMinor: 7000, Currency: "AED",
			CounterpartyIban: txt(mustIBAN(t, "5555555555555555")), CreditorIban: txt(mustIBAN(t, "6666666666666666")),
			CounterpartyName: txt("Omar Test"), CounterpartyAgentBic: txt(testBIC), Uetr: txt(u), EndToEndID: txt("E2E-in")}
		var err error
		if inbound, err = st.CreatePayment(ctx, svc, in); err != nil {
			t.Fatal(err)
		}
		in.ID = uuid.New()
		_, err = st.CreatePayment(ctx, svc, in)
		wantErr(t, err, store.ErrDuplicateUETR)
		got, err := st.GetPaymentByUETR(ctx, svc, u)
		if err != nil || got.ID != inbound.ID {
			t.Fatalf("by uetr %v %v", got.ID, err)
		}
		if _, err := st.CreatePayment(ctx, svc, store.NewPayment{ID: uuid.New(), Kind: store.KindInbound, AmountMinor: 1,
			Currency: "AED", CounterpartyIban: txt(mustIBAN(t, "5555555555555555")), CounterpartyName: txt("x"),
			CounterpartyAgentBic: txt(testBIC), Uetr: txt(strings.ToUpper(u)), EndToEndID: txt("e")}); !errors.Is(err, store.ErrInvalid) {
			t.Fatalf("upper-case UETR: %v", err)
		}
		if _, err = st.RecordInboundDecision(ctx, svc, inbound.ID, store.InboundDecision{CustomerID: cust, AccountID: acct,
			Screening: store.Screening{Status: sqlcgen.PaymentsScreeningStatusClear, ListVersion: "un-test"}}); err != nil {
			t.Fatal(err)
		}
		if inbound, err = move(inbound, store.StateCreated, store.StateSettled, func(tr *store.Transition) { tr.LedgerTxnID = id(uuid.New()) }); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("returns: posted once, never above the original", func(t *testing.T) {
		ret := func(amount int64) store.NewPayment {
			return store.NewPayment{ID: uuid.New(), Kind: store.KindReturn, AmountMinor: amount, Currency: "AED",
				CustomerID: id(cust), DebtorAccountID: id(acct), OriginalPaymentID: id(inbound.ID), ReturnReasonCode: txt("AC04")}
		}
		_, err := st.CreatePayment(ctx, svc, ret(7001))
		wantErr(t, err, store.ErrReturnNotAllowed)
		_, err = move(inbound, store.StateSettled, store.StateReturned, nil)
		wantErr(t, err, store.ErrReturnNotAllowed)
		r, err := st.CreatePayment(ctx, svc, ret(7000))
		if err != nil {
			t.Fatal(err)
		}
		_, err = st.CreatePayment(ctx, svc, ret(7000))
		wantErr(t, err, store.ErrReturnExists)
		if _, err = move(r, store.StateCreated, store.StateSettled, func(tr *store.Transition) { tr.LedgerTxnID = id(uuid.New()) }); err != nil {
			t.Fatal(err)
		}
		if _, err = move(inbound, store.StateSettled, store.StateReturned, nil); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("idempotency: 16 concurrent begins, one winner, the rest see it", func(t *testing.T) {
		const n = 16
		ref := store.KeyRef{ClientID: "app-1", Key: "race-1"}
		var wg sync.WaitGroup
		results := make([]store.Begun, n)
		errs := make([]error, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				p := store.NewPayment{ID: uuid.New(), Kind: store.KindInternal, AmountMinor: 100, Currency: "AED",
					CustomerID: id(cust), DebtorAccountID: id(acct), CreditorAccountID: id(uuid.New())}
				results[i], errs[i] = st.Begin(ctx, svc, store.Claim{KeyRef: ref, Operation: "create_transfer", RequestHash: hash(7)}, &p)
			}(i)
		}
		close(start)
		wg.Wait()
		var claimed, inProgress int
		var winner uuid.UUID
		for i := 0; i < n; i++ {
			if errs[i] != nil {
				t.Fatalf("begin %d: %v", i, errs[i])
			}
			switch results[i].Outcome {
			case store.Claimed:
				claimed++
				winner = results[i].Payment.ID
			case store.InProgress:
				inProgress++
			}
		}
		if claimed != 1 || inProgress != n-1 {
			t.Fatalf("claimed %d, in progress %d", claimed, inProgress)
		}
		for i := 0; i < n; i++ {
			if results[i].Key.PaymentID.Bytes != winner {
				t.Fatalf("result %d sees payment %v, want %v", i, results[i].Key.PaymentID, winner)
			}
		}
		var payments int
		if err := d.App.QueryRow(ctx, `SELECT count(*) FROM payments.payments p
			JOIN payments.idempotency_keys k ON k.payment_id = p.id WHERE k.key = 'race-1'`).Scan(&payments); err != nil || payments != 1 {
			t.Fatalf("payments for the key: %d %v", payments, err)
		}

		// Same key, different request: refused, never served the old answer.
		_, err := st.Begin(ctx, svc, store.Claim{KeyRef: ref, Operation: "create_transfer", RequestHash: hash(8)}, nil)
		wantErr(t, err, store.ErrIdempotencyKeyReused)
		_, err = st.Begin(ctx, svc, store.Claim{KeyRef: ref, Operation: "add_payee", RequestHash: hash(7)}, nil)
		wantErr(t, err, store.ErrIdempotencyKeyReused)

		// Keys are per client and per service.
		if b, err := st.Begin(ctx, svc, store.Claim{KeyRef: store.KeyRef{ClientID: "app-2", Key: "race-1"},
			Operation: "create_transfer", RequestHash: hash(7)}, nil); err != nil || b.Outcome != store.Claimed {
			t.Fatalf("other client: %v %v", b.Outcome, err)
		}
		if b, err := st.Begin(ctx, db.Identity{Service: "prove", Actor: "system:prove"}, store.Claim{KeyRef: ref,
			Operation: "create_transfer", RequestHash: hash(7)}, nil); err != nil || b.Outcome != store.Claimed {
			t.Fatalf("other service: %v %v", b.Outcome, err)
		}

		// Recovery takes over only a stale attempt.
		_, err = st.Reclaim(ctx, svc, ref, time.Now().Add(-time.Hour))
		wantErr(t, err, store.ErrIdempotencyKeyNotInProgress)
		if _, err := st.Reclaim(ctx, svc, ref, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}

		// Completed with the final state; a retry gets the stored response.
		// An internal payment settles only once approved (migration 00002).
		_, err = st.TransitionPayment(ctx, svc, store.Transition{ID: winner, FromState: store.StateCreated,
			ToState: store.StateSettled, LedgerTxnID: id(uuid.New())}, nil)
		wantErr(t, err, store.ErrApprovalNotAllowed)
		allow(t, st, winner)
		if _, err := st.Approve(ctx, svc, winner, store.Limits{Single: 1 << 40, Daily: 1 << 40, Monthly: 1 << 40}); err != nil {
			t.Fatal(err)
		}
		_, err = st.TransitionPayment(ctx, svc, store.Transition{ID: winner, FromState: store.StateCreated,
			ToState: store.StateSettled, LedgerTxnID: id(uuid.New())},
			&store.Finish{KeyRef: ref, Response: store.Response{Code: 0, Body: []byte("stored-response")}})
		if err != nil {
			t.Fatal(err)
		}
		b, err := st.Begin(ctx, svc, store.Claim{KeyRef: ref, Operation: "create_transfer", RequestHash: hash(7)}, nil)
		if err != nil || b.Outcome != store.Replay || string(b.Key.ResponseBody) != "stored-response" ||
			b.Key.State != store.KeyCompleted || !b.Key.CompletedAt.Valid {
			t.Fatalf("replay %v %+v %v", b.Outcome, b.Key, err)
		}
		_, err = st.Complete(ctx, svc, ref, store.Response{Body: []byte("other")})
		wantErr(t, err, store.ErrIdempotencyKeyNotInProgress)
		wantCode(t, exec(ctx, d.App, `UPDATE payments.idempotency_keys SET response_body = 'x' WHERE key = 'race-1'`), "MP002")
	})

	t.Run("idempotency: failed keys replay the error; keys are kept 24 hours", func(t *testing.T) {
		ref := store.KeyRef{ClientID: "app-1", Key: "fail-1"}
		if _, err := st.Begin(ctx, svc, store.Claim{KeyRef: ref, Operation: "create_transfer", RequestHash: hash(9)}, nil); err != nil {
			t.Fatal(err)
		}
		_, err := st.Fail(ctx, svc, ref, store.Response{Code: 0})
		wantErr(t, err, store.ErrInvalid) // failed needs an error code
		if _, err := st.Fail(ctx, svc, ref, store.Response{Code: 9, Body: []byte("limit")}); err != nil {
			t.Fatal(err)
		}
		b, err := st.Begin(ctx, svc, store.Claim{KeyRef: ref, Operation: "create_transfer", RequestHash: hash(9)}, nil)
		if err != nil || b.Outcome != store.Replay || b.Key.ResponseCode.Int32 != 9 {
			t.Fatalf("failed replay %v %+v %v", b.Outcome, b.Key, err)
		}
		_, err = st.ReapKeys(ctx, svc, time.Now().Add(time.Minute))
		wantErr(t, err, store.ErrIdempotencyKeyFinal)
		if _, err := d.Super.Exec(ctx, `BEGIN; SET LOCAL session_replication_role = replica;
			UPDATE payments.idempotency_keys SET completed_at = now() - interval '25 hours' WHERE key = 'fail-1'; COMMIT;`); err != nil {
			t.Fatal(err)
		}
		n, err := st.ReapKeys(ctx, svc, time.Now().Add(-24*time.Hour))
		if err != nil || n != 1 {
			t.Fatalf("reaped %d %v", n, err)
		}
		wantCode(t, exec(ctx, d.App, `DELETE FROM payments.idempotency_keys WHERE key = 'race-1'`), "MP005")
	})

	t.Run("the app cannot rewrite history or amounts", func(t *testing.T) {
		for _, sql := range []string{
			`UPDATE payments.payments SET amount_minor = 1`,
			`UPDATE payments.payments SET counterparty_iban = counterparty_iban`,
			`UPDATE payments.payments SET uetr = uetr`,
			`UPDATE payments.payments SET created_at = now()`,
			`DELETE FROM payments.payments`,
			`DELETE FROM payments.payees`,
			`INSERT INTO payments.payment_events (payment_id, to_state, service, actor) SELECT id, 'settled', 'x', 'system:x' FROM payments.payments LIMIT 1`,
			`UPDATE payments.payment_events SET actor = 'user:evil'`,
			`DELETE FROM payments.payment_events`,
			`INSERT INTO payments.audit_log (seq, service, actor, action, subject, hash) VALUES (99, 'x', 'system:x', 'a.b', 's', '\x00')`,
			`UPDATE payments.audit_log SET actor = 'user:evil'`,
			`UPDATE payments.idempotency_keys SET request_hash = request_hash`,
			`UPDATE payments.idempotency_keys SET service = 'prove'`,
		} {
			wantCode(t, exec(ctx, d.App, sql), "42501")
		}
		wantCode(t, asOwner(ctx, d.Super, `UPDATE payments.payment_events SET actor = 'user:evil'`), "MP004")
		wantCode(t, asOwner(ctx, d.Super, `DELETE FROM payments.payment_events`), "MP004")
		wantCode(t, asOwner(ctx, d.Super, `UPDATE payments.audit_log SET actor = 'user:evil'`), "ML014")
	})

	t.Run("reader and auditor see masked counterparties only", func(t *testing.T) {
		for _, pool := range []*pgxpool.Pool{d.Reader, d.Auditor} {
			for _, sql := range []string{
				`SELECT counterparty_iban FROM payments.payments`,
				`SELECT creditor_iban FROM payments.payments`,
				`SELECT counterparty_name FROM payments.payments`,
				`SELECT remittance_info FROM payments.payments`,
				`SELECT iban FROM payments.payees`,
				`SELECT name FROM payments.payees`,
				`SELECT response_body FROM payments.idempotency_keys`,
				`SELECT request_hash FROM payments.idempotency_keys`,
				`UPDATE payments.payments SET state = state`,
			} {
				_, err := pool.Exec(ctx, sql)
				wantCode(t, err, "42501")
			}
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(counterparty_iban_masked) FROM payments.payments`).Scan(&n); err != nil || n == 0 {
				t.Fatalf("masked read: %d %v", n, err)
			}
		}
		_, err := d.Reader.Exec(ctx, `SELECT * FROM payments.audit_log`)
		wantCode(t, err, "42501")
	})

	t.Run("payee deletion is soft and final; audit chain verifies", func(t *testing.T) {
		_, err := st.DeletePayee(ctx, svc, uuid.New(), payee.ID)
		wantErr(t, err, store.ErrNotFound)
		if _, err := st.DeletePayee(ctx, svc, cust, payee.ID); err != nil {
			t.Fatal(err)
		}
		_, err = st.RecordPayeeScreening(ctx, svc, payee.ID, sqlcgen.PaymentsScreeningStatusClear, "v2")
		wantErr(t, err, store.ErrNotFound)
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payees SET deleted_at = NULL WHERE id = $1`, payee.ID), "MP006")
		_, err = st.CreatePayment(ctx, svc, store.NewPayment{ID: uuid.New(), Kind: store.KindOutbound, AmountMinor: 1,
			Currency: "AED", CustomerID: id(cust), DebtorAccountID: id(acct), PayeeID: id(payee.ID),
			Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-del")})
		wantErr(t, err, store.ErrPayeeNotUsable)

		var actions []string
		rows, err := d.Auditor.Query(ctx, `SELECT action FROM payments.audit_log ORDER BY seq`)
		if err != nil {
			t.Fatal(err)
		}
		if actions, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(actions) != "[payee.added payee.added payee.screened payee.deleted]" {
			t.Fatalf("audit actions %v", actions)
		}
		problems, err := audit.Verify(ctx, d.Auditor, "payments")
		if err != nil || len(problems) != 0 {
			t.Fatalf("verify: %v %v", problems, err)
		}
		if _, err := d.Super.Exec(ctx, `BEGIN; SET LOCAL session_replication_role = replica;
			UPDATE payments.audit_log SET actor = 'user:evil' WHERE seq = 2; COMMIT;`); err != nil {
			t.Fatal(err)
		}
		problems, err = audit.Verify(ctx, d.Auditor, "payments")
		if err != nil || len(problems) == 0 {
			t.Fatalf("tampering not detected: %v %v", problems, err)
		}
	})
}
