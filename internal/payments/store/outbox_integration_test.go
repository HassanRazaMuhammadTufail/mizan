package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/consumer"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/cardstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// TestMigrationOutboxBlockIsCurrent fails if the outbox fragment in
// payments migration 00006 differs from what outbox.SQL("payments")
// renders now.
func TestMigrationOutboxBlockIsCurrent(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(paymentstest.RepoRoot(t), "migrations/payments/00006_outbox.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.CheckBlock(string(b), store.Schema); err != nil {
		t.Fatal(err)
	}
}

// outboxRow is one payments outbox row as the superuser reads it.
type outboxRow struct {
	eventID, aggType, aggID, evType, producer string
	seq                                       int64
	payload                                   *anypb.Any
}

func paymentsOutbox(t *testing.T, root *pgxpool.Pool) []outboxRow {
	t.Helper()
	rs, err := root.Query(context.Background(), `SELECT event_id::text, aggregate_type, aggregate_id, event_type,
		producer, sequence, payload_type, payload FROM payments.outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []outboxRow
	for rs.Next() {
		var r outboxRow
		var typ string
		var body []byte
		if err := rs.Scan(&r.eventID, &r.aggType, &r.aggID, &r.evType, &r.producer, &r.seq, &typ, &body); err != nil {
			t.Fatal(err)
		}
		r.payload = &anypb.Any{TypeUrl: typ, Value: body}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestOutbox: exactly one payment.settled per payment that settles, in the
// transaction that settles it, for every kind; nothing for any other state
// change, for a rolled-back settlement or a retry; no IBAN or name in a
// payload; what AML's consumer turns into movements; and the publisher
// delivers the rows to Kafka as envelopes.
func TestOutbox(t *testing.T) {
	d := paymentstest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App, store.WithCounterpartyKey(paymentstest.RefKey))
	if err != nil {
		t.Fatal(err)
	}
	limits := store.Limits{Single: 1 << 40, Daily: 1 << 40, Monthly: 1 << 40}
	sys := db.Identity{Service: "payments", Actor: "system:rail"}
	cust, acct, cust2, acct2 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	payeeIBAN, otherIBAN := mustIBAN(t, "1234567890123456"), mustIBAN(t, "5555555555555555")
	const payeeName, senderName = "Mariam Al Hashimi", "Omar Test"

	// rowsFor is the outbox rows of one payment.
	rowsFor := func(t *testing.T, pid uuid.UUID) []outboxRow {
		t.Helper()
		var out []outboxRow
		for _, r := range paymentsOutbox(t, d.Super) {
			if r.aggID == pid.String() {
				out = append(out, r)
			}
		}
		return out
	}
	// settledOf checks a payment's one row and decodes it.
	settledOf := func(t *testing.T, pid uuid.UUID) *eventsv1.PaymentSettled {
		t.Helper()
		rs := rowsFor(t, pid)
		if len(rs) != 1 {
			t.Fatalf("payment %s has %d outbox rows, want 1", pid, len(rs))
		}
		r := rs[0]
		if r.aggType != "payment" || r.evType != store.TypePaymentSettled || r.producer != "payments" || r.seq != 1 {
			t.Fatalf("row %+v", r)
		}
		var p eventsv1.PaymentSettled
		if err := r.payload.UnmarshalTo(&p); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{payeeIBAN, otherIBAN, payeeName, senderName, "****"} {
			if strings.Contains(string(r.payload.GetValue()), s) {
				t.Fatalf("payload carries %q", s)
			}
		}
		if p.GetPaymentId() != pid.String() || p.GetChannel() != eventsv1.PaymentChannel_PAYMENT_CHANNEL_TRANSFER ||
			!p.GetSettledAt().IsValid() || time.Since(p.GetSettledAt().AsTime()) > time.Minute {
			t.Fatalf("event %+v", &p)
		}
		return &p
	}
	movements := func(t *testing.T, p *eventsv1.PaymentSettled) int {
		t.Helper()
		body, err := anypb.New(p)
		if err != nil {
			t.Fatal(err)
		}
		ms, err := consumer.Movements(&eventsv1.Envelope{SchemaVersion: 1, Payload: body})
		if err != nil {
			t.Fatalf("AML refuses the event: %v", err)
		}
		return len(ms)
	}
	newInternal := func(t *testing.T, key string) store.Payment {
		t.Helper()
		p := store.NewPayment{ID: uuid.New(), Kind: store.KindInternal, AmountMinor: 950000, Currency: "AED",
			CustomerID: id(cust), DebtorAccountID: id(acct), CreditorAccountID: id(acct2)}
		b, err := st.Begin(ctx, svc, store.Claim{KeyRef: store.KeyRef{ClientID: "app-1", Key: key},
			Operation: "create_transfer", RequestHash: hash(3)}, &p)
		if err != nil || b.Outcome != store.Claimed {
			t.Fatalf("begin %v %v", b.Outcome, err)
		}
		allow(t, st, b.Payment.ID)
		if _, err := st.Approve(ctx, svc, b.Payment.ID, limits); err != nil {
			t.Fatal(err)
		}
		return b.Payment
	}
	settleInternal := func(p store.Payment, key string) (store.Payment, error) {
		return st.TransitionPayment(ctx, svc, store.Transition{ID: p.ID, FromState: store.StateCreated,
			ToState: store.StateSettled, LedgerTxnID: id(uuid.New()), CreditorCustomerID: id(cust2)},
			&store.Finish{KeyRef: store.KeyRef{ClientID: "app-1", Key: key}, Response: store.Response{Body: []byte("ok")}})
	}

	t.Run("internal: one event naming both customers, in the settling transaction", func(t *testing.T) {
		p := newInternal(t, "int-1")
		if n := len(rowsFor(t, p.ID)); n != 0 {
			t.Fatalf("%d rows before settling", n)
		}
		s, err := settleInternal(p, "int-1")
		if err != nil {
			t.Fatal(err)
		}
		if s.CreditorCustomerID.Bytes != cust2 {
			t.Fatalf("creditor customer %v", s.CreditorCustomerID)
		}
		ev := settledOf(t, p.ID)
		if ev.GetAmountMinor() != 950000 || ev.GetCurrency() != "AED" ||
			ev.GetDebtor().GetCustomerId() != cust.String() || ev.GetDebtor().GetAccountId() != acct.String() ||
			ev.GetCreditor().GetCustomerId() != cust2.String() || ev.GetCreditor().GetAccountId() != acct2.String() ||
			ev.GetDebtor().GetExternalRef() != "" || ev.GetCreditor().GetExternalRef() != "" || ev.GetPayeeId() != "" ||
			!ev.GetSettledAt().AsTime().Equal(s.UpdatedAt.Time) {
			t.Fatalf("event %+v", ev)
		}
		if n := movements(t, ev); n != 2 {
			t.Fatalf("AML stores %d movements, want 2 (out and in)", n)
		}
		// A retry of the same settlement is stale and writes nothing.
		_, err = settleInternal(p, "int-1")
		wantErr(t, err, store.ErrStaleState)
		if n := len(rowsFor(t, p.ID)); n != 1 {
			t.Fatalf("%d rows after a retry", n)
		}
		// The creditor customer is set once, only when an internal transfer settles.
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET creditor_customer_id = $2 WHERE id = $1`, p.ID, uuid.New()), "MP008")
	})

	t.Run("rolled back with the settlement: no row", func(t *testing.T) {
		p := newInternal(t, "int-2")
		// The key is already final, so finishing it fails after the
		// transition and the event were written: all of it rolls back.
		if _, err := st.Complete(ctx, svc, store.KeyRef{ClientID: "app-1", Key: "int-2"}, store.Response{Body: []byte("x")}); err != nil {
			t.Fatal(err)
		}
		_, err := settleInternal(p, "int-2")
		wantErr(t, err, store.ErrIdempotencyKeyNotInProgress)
		if n := len(rowsFor(t, p.ID)); n != 0 {
			t.Fatalf("%d rows for a rolled-back settlement", n)
		}
		if got, _ := st.GetPayment(ctx, svc, p.ID); got.State != store.StateCreated {
			t.Fatalf("state %s", got.State)
		}
		// Not outside the settling update.
		wantCode(t, exec(ctx, d.App, `UPDATE payments.payments SET creditor_customer_id = $2 WHERE id = $1`, p.ID, uuid.New()), "MP008")
	})

	var payee store.Payee
	var outbound store.Payment
	t.Run("outbound: the payee, and the creditor by keyed reference; nothing before settled", func(t *testing.T) {
		var err error
		payee, err = st.AddPayee(ctx, svc, store.NewPayee{ID: uuid.New(), CustomerID: cust, Iban: payeeIBAN,
			Name: payeeName, AgentBic: testBIC})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordPayeeScreening(ctx, svc, payee.ID, sqlcgen.PaymentsScreeningStatusClear, "un-test"); err != nil {
			t.Fatal(err)
		}
		np := store.NewPayment{ID: uuid.New(), Kind: store.KindOutbound, AmountMinor: 12345, Currency: "AED",
			CustomerID: id(cust), DebtorAccountID: id(acct), PayeeID: id(payee.ID), Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-o")}
		p, err := st.CreatePayment(ctx, svc, np)
		if err != nil {
			t.Fatal(err)
		}
		allow(t, st, p.ID)
		if _, err := st.Approve(ctx, svc, p.ID, limits); err != nil {
			t.Fatal(err)
		}
		steps := []store.Transition{
			{ID: p.ID, FromState: store.StateCreated, ToState: store.StateHeld, LedgerHoldID: id(uuid.New())},
			{ID: p.ID, FromState: store.StateHeld, ToState: store.StateSent},
			{ID: p.ID, FromState: store.StateSent, ToState: store.StateUnknown},
		}
		for _, s := range steps {
			if _, err := st.TransitionPayment(ctx, svc, s, nil); err != nil {
				t.Fatal(err)
			}
		}
		if n := len(rowsFor(t, p.ID)); n != 0 {
			t.Fatalf("%d rows before settled", n)
		}
		// Without the key the settlement is refused, and nothing changes.
		bare, err := store.New(d.App)
		if err != nil {
			t.Fatal(err)
		}
		settle := store.Transition{ID: p.ID, FromState: store.StateUnknown, ToState: store.StateSettled,
			LedgerTxnID: id(uuid.New()), RailStatus: rail(sqlcgen.PaymentsRailStatusACSC)}
		_, err = bare.TransitionPayment(ctx, svc, settle, nil)
		wantErr(t, err, store.ErrNoCounterpartyKey)
		if got, _ := st.GetPayment(ctx, svc, p.ID); got.State != store.StateUnknown || len(rowsFor(t, p.ID)) != 0 {
			t.Fatalf("state %s after a refused settlement", got.State)
		}
		if outbound, err = st.TransitionPayment(ctx, svc, settle, nil); err != nil {
			t.Fatal(err)
		}
		ev := settledOf(t, p.ID)
		if ev.GetDebtor().GetCustomerId() != cust.String() || ev.GetDebtor().GetAccountId() != acct.String() ||
			ev.GetCreditor().GetCustomerId() != "" || ev.GetCreditor().GetAccountId() != "" ||
			ev.GetCreditor().GetExternalRef() != store.CounterpartyRef(paymentstest.RefKey, payeeIBAN) ||
			ev.GetPayeeId() != payee.ID.String() || !ev.GetPayeeCreatedAt().AsTime().Equal(payee.CreatedAt.Time) ||
			ev.GetAmountMinor() != 12345 {
			t.Fatalf("event %+v", ev)
		}
		if n := movements(t, ev); n != 1 {
			t.Fatalf("AML stores %d movements, want 1", n)
		}
	})

	t.Run("outbound voided, inbound rejected or held: nothing", func(t *testing.T) {
		np := store.NewPayment{ID: uuid.New(), Kind: store.KindOutbound, AmountMinor: 100, Currency: "AED",
			CustomerID: id(cust), DebtorAccountID: id(acct), PayeeID: id(payee.ID), Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-v")}
		p, err := st.CreatePayment(ctx, svc, np)
		if err != nil {
			t.Fatal(err)
		}
		allow(t, st, p.ID)
		if _, err := st.Approve(ctx, svc, p.ID, limits); err != nil {
			t.Fatal(err)
		}
		for _, s := range []store.Transition{
			{ID: p.ID, FromState: store.StateCreated, ToState: store.StateHeld, LedgerHoldID: id(uuid.New())},
			{ID: p.ID, FromState: store.StateHeld, ToState: store.StateVoided, LedgerVoidID: id(uuid.New()), Reason: txt("rail_refused")},
		} {
			if s.FromState == store.StateHeld {
				if _, err := st.RecordRefusal(ctx, svc, p.ID, "rail_refused"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.TransitionPayment(ctx, svc, s, nil); err != nil {
				t.Fatal(err)
			}
		}
		in, err := st.CreatePayment(ctx, sys, store.NewPayment{ID: uuid.New(), Kind: store.KindInbound, AmountMinor: 100,
			Currency: "AED", CounterpartyIban: txt(otherIBAN), CounterpartyName: txt(senderName),
			CounterpartyAgentBic: txt(testBIC), CreditorIban: txt(mustIBAN(t, "6666666666666666")),
			Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-h")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordInboundDecision(ctx, sys, in.ID, store.InboundDecision{CustomerID: cust, AccountID: acct,
			Screening: store.Screening{Status: sqlcgen.PaymentsScreeningStatusPotentialMatch, ListVersion: "un-test"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.TransitionPayment(ctx, sys, store.Transition{ID: in.ID, FromState: store.StateCreated,
			ToState: store.StateHeld, LedgerSuspenseTxnID: id(uuid.New())}, nil); err != nil {
			t.Fatal(err)
		}
		rej, err := st.CreatePayment(ctx, sys, store.NewPayment{ID: uuid.New(), Kind: store.KindInbound, AmountMinor: 100,
			Currency: "AED", CounterpartyIban: txt(otherIBAN), CounterpartyName: txt(senderName),
			CounterpartyAgentBic: txt(testBIC), CreditorIban: txt(mustIBAN(t, "6666666666666666")),
			Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-j")})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.RejectInbound(ctx, sys, rej.ID, "account_not_found", "AC01", nil); err != nil {
			t.Fatal(err)
		}
		for _, pid := range []uuid.UUID{p.ID, in.ID, rej.ID} {
			if n := len(rowsFor(t, pid)); n != 0 {
				t.Fatalf("payment %s: %d rows", pid, n)
			}
		}
	})

	t.Run("inbound credited, then returned: one event each, the return's naming the sender's bank", func(t *testing.T) {
		in, err := st.CreatePayment(ctx, sys, store.NewPayment{ID: uuid.New(), Kind: store.KindInbound, AmountMinor: 800000,
			Currency: "AED", CounterpartyIban: txt(otherIBAN), CounterpartyName: txt(senderName),
			CounterpartyAgentBic: txt(testBIC), CreditorIban: txt(mustIBAN(t, "6666666666666666")),
			Uetr: txt(mustUETR(t)), EndToEndID: txt("E2E-i")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordInboundDecision(ctx, sys, in.ID, store.InboundDecision{CustomerID: cust2, AccountID: acct2,
			Screening: store.Screening{Status: sqlcgen.PaymentsScreeningStatusClear, ListVersion: "un-test"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.TransitionPayment(ctx, sys, store.Transition{ID: in.ID, FromState: store.StateCreated,
			ToState: store.StateSettled, LedgerTxnID: id(uuid.New())}, nil); err != nil {
			t.Fatal(err)
		}
		ref := store.CounterpartyRef(paymentstest.RefKey, otherIBAN)
		ev := settledOf(t, in.ID)
		if ev.GetDebtor().GetExternalRef() != ref || ev.GetDebtor().GetCustomerId() != "" ||
			ev.GetCreditor().GetCustomerId() != cust2.String() || ev.GetCreditor().GetAccountId() != acct2.String() {
			t.Fatalf("event %+v", ev)
		}
		ret, err := st.CreatePayment(ctx, svc, store.NewPayment{ID: uuid.New(), Kind: store.KindReturn, AmountMinor: 800000,
			Currency: "AED", CustomerID: id(cust2), DebtorAccountID: id(acct2), OriginalPaymentID: id(in.ID),
			ReturnReasonCode: txt("AC04")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.SettleReturn(ctx, svc, ret, uuid.New()); err != nil {
			t.Fatal(err)
		}
		rev := settledOf(t, ret.ID)
		if rev.GetDebtor().GetCustomerId() != cust2.String() || rev.GetDebtor().GetAccountId() != acct2.String() ||
			rev.GetCreditor().GetExternalRef() != ref {
			t.Fatalf("return event %+v", rev)
		}
		if n := len(rowsFor(t, in.ID)); n != 1 {
			t.Fatalf("the returned payment has %d rows, want its settlement only", n)
		}
		// The outbound payment's return: money back in from the payee's bank.
		oret, err := st.CreatePayment(ctx, svc, store.NewPayment{ID: uuid.New(), Kind: store.KindReturn, AmountMinor: 12345,
			Currency: "AED", CustomerID: id(cust), CreditorAccountID: id(acct), OriginalPaymentID: id(outbound.ID),
			ReturnReasonCode: txt("AC04")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.SettleReturn(ctx, svc, oret, uuid.New()); err != nil {
			t.Fatal(err)
		}
		oev := settledOf(t, oret.ID)
		if oev.GetDebtor().GetExternalRef() != store.CounterpartyRef(paymentstest.RefKey, payeeIBAN) ||
			oev.GetCreditor().GetCustomerId() != cust.String() || oev.GetCreditor().GetAccountId() != acct.String() {
			t.Fatalf("return event %+v", oev)
		}
		if movements(t, rev) != 1 || movements(t, oev) != 1 {
			t.Fatal("AML movements of the returns")
		}
	})

	t.Run("sequences are gap-free per payment; the app cannot read the outbox", func(t *testing.T) {
		seqs := map[string][]int64{}
		for _, r := range paymentsOutbox(t, d.Super) {
			seqs[r.aggID] = append(seqs[r.aggID], r.seq)
		}
		for agg, ss := range seqs {
			for i, s := range ss {
				if s != int64(i+1) {
					t.Fatalf("aggregate %s sequences %v", agg, ss)
				}
			}
		}
		if len(seqs) != 5 {
			t.Fatalf("%d settled payments in the outbox, want 5", len(seqs))
		}
		wantCode(t, exec(ctx, d.App, `SELECT 1 FROM payments.outbox`), "42501")
		wantCode(t, exec(ctx, d.Reader, `SELECT 1 FROM payments.outbox`), "42501")
	})

	t.Run("the publisher delivers every event to Kafka as an envelope", func(t *testing.T) {
		brokers := cardstest.StartKafka(t)
		cardstest.CreateTopic(t, brokers, store.Topic)
		pub, err := outbox.New(outbox.Config{Schema: store.Schema, DSN: d.Publisher, AllowInsecureForTests: true,
			Kafka: []kgo.Opt{kgo.SeedBrokers(brokers...)}, LeaseRetry: 100 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		pctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- pub.Run(pctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("publisher: %v", err)
			}
		}()
		rows := paymentsOutbox(t, d.Super)
		envs := cardstest.Consume(t, brokers, store.Topic, len(rows))
		byID := map[string]*eventsv1.Envelope{}
		for _, e := range envs {
			byID[e.GetEventId()] = e
		}
		for _, r := range rows {
			e := byID[r.eventID]
			if e == nil || e.GetAggregateType() != "payment" || e.GetAggregateId() != r.aggID || e.GetEventType() != r.evType ||
				int64(e.GetSequence()) != r.seq || e.GetProducer() != "payments" || e.GetSchemaVersion() != 1 || //nolint:gosec // small
				!proto.Equal(e.GetPayload(), r.payload) {
				t.Fatalf("envelope %v for row %+v", e, r)
			}
			if _, err := consumer.Movements(e); err != nil {
				t.Fatalf("AML refuses the published event: %v", err)
			}
		}
		var unpublished int
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if err := d.Super.QueryRow(ctx, `SELECT count(*) FROM payments.outbox WHERE published_at IS NULL`).Scan(&unpublished); err != nil {
				t.Fatal(err)
			}
			if unpublished == 0 {
				break
			}
		}
		if unpublished != 0 {
			t.Fatalf("%d rows not marked published", unpublished)
		}
	})
}
