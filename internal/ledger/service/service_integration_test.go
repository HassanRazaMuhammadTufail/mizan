package service_test

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
)

const (
	debit  = ledgerv1.EntrySide_ENTRY_SIDE_DEBIT
	credit = ledgerv1.EntrySide_ENTRY_SIDE_CREDIT
)

type env struct {
	t      *testing.T
	client ledgerv1.LedgerServiceClient
	health healthpb.HealthClient
	db     ledgertest.DB
	svc    *service.Service
	aani   string // a settlement account opened for the tests
	cards  string
}

// as returns a context that calls as the given service and actor.
func as(svc, actor string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(),
		service.ServiceHeader, svc, service.ActorHeader, actor)
}

var (
	payments = as("payments", "system:test")
	alice    = as("customers", "user:alice")
	bob      = as("customers", "user:bob")
)

// newEnv runs the real gRPC server over bufconn against a migrated
// database, connected as a plain member of mizan_ledger_app.
func newEnv(t *testing.T) *env {
	t.Helper()
	ldb := ledgertest.New(t)
	svc := service.New(store.New(ldb.App), service.MetadataIdentity{}, slog.New(slog.DiscardHandler))
	srv := service.NewGRPCServer(svc, service.ServerOptions{Logger: slog.New(slog.DiscardHandler)})
	ln := bufconn.Listen(1 << 20)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	e := &env{t: t, client: ledgerv1.NewLedgerServiceClient(conn), health: healthpb.NewHealthClient(conn), db: ldb, svc: svc}
	e.aani = e.open(&ledgerv1.OpenAccountRequest{Code: "settlement:test-aani:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"}).GetId()
	e.cards = e.open(&ledgerv1.OpenAccountRequest{Code: "settlement:test-cards:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"}).GetId()
	return e
}

func (e *env) open(r *ledgerv1.OpenAccountRequest) *ledgerv1.Account {
	e.t.Helper()
	a, err := e.client.OpenAccount(payments, r)
	if err != nil {
		e.t.Fatalf("open %s: %v", r.GetCode(), err)
	}
	return a
}

// customer opens a customer deposit account that may not go below
// -overdraft.
func (e *env) customer(overdraft int64) string {
	e.t.Helper()
	cust := uuid.NewString()
	return e.open(&ledgerv1.OpenAccountRequest{
		Code: "cust:" + cust + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED", CustomerId: cust,
		ProductCode: "current", BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS,
		OverdraftLimitMinor: overdraft,
	}).GetId()
}

func leg(acct string, side ledgerv1.EntrySide, amt int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountId: acct, Side: side, AmountMinor: amt, Currency: "AED"}
}

// fund credits a customer account from the Aani settlement account.
func (e *env) fund(acct string, amt int64) {
	e.t.Helper()
	if _, err := e.client.Post(payments, &ledgerv1.PostRequest{
		IdempotencyKey: "fund-" + uuid.NewString(), Code: "payment_in",
		Entries: []*ledgerv1.Entry{leg(e.aani, debit, amt), leg(acct, credit, amt)},
	}); err != nil {
		e.t.Fatalf("fund: %v", err)
	}
}

func transfer(key, from, to string, amt int64) *ledgerv1.PostRequest {
	return &ledgerv1.PostRequest{IdempotencyKey: key, Code: "transfer",
		Entries: []*ledgerv1.Entry{leg(from, debit, amt), leg(to, credit, amt)}}
}

func hold(key, from, to string, amt int64) *ledgerv1.CreateHoldRequest {
	return &ledgerv1.CreateHoldRequest{IdempotencyKey: key, Code: "card_auth",
		Entries: []*ledgerv1.Entry{leg(from, debit, amt), leg(to, credit, amt)}}
}

func (e *env) balances(acct string) (posted, pending, available int64) {
	e.t.Helper()
	a, err := e.client.GetAccount(payments, &ledgerv1.GetAccountRequest{AccountId: acct})
	if err != nil {
		e.t.Fatal(err)
	}
	return a.GetPostedBalanceMinor(), a.GetPendingBalanceMinor(), a.GetAvailableBalanceMinor()
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Owner.Exec(context.Background(), q, args...); err != nil {
		e.t.Fatal(err)
	}
}

func wantErr(t *testing.T, err error, code codes.Code, reason string) {
	t.Helper()
	if status.Code(err) != code || ledgererr.Reason(err) != reason {
		t.Fatalf("got %v (reason %q), want %v %s", status.Code(err), ledgererr.Reason(err), code, reason)
	}
}

// must(call())(t) returns call's value, failing t on its error.
func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func TestIntegrationLedgerService(t *testing.T) {
	e := newEnv(t)

	t.Run("health", func(t *testing.T) {
		r := must(e.health.Check(context.Background(), &healthpb.HealthCheckRequest{Service: "mizan.ledger.v1.LedgerService"}))(t)
		if r.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			t.Fatalf("health = %v", r.GetStatus())
		}
	})

	t.Run("identity required", func(t *testing.T) {
		_, err := e.client.GetAccount(context.Background(), &ledgerv1.GetAccountRequest{AccountId: e.aani})
		wantErr(t, err, codes.Unauthenticated, "IDENTITY_MISSING")
		_, err = e.client.Post(as("payments", "nobody"), transfer("k", e.aani, e.cards, 1))
		wantErr(t, err, codes.Unauthenticated, "IDENTITY_MISSING")
	})

	t.Run("invalid request", func(t *testing.T) {
		_, err := e.client.Post(payments, &ledgerv1.PostRequest{Code: "transfer"})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
	})

	t.Run("open account is idempotent by code", func(t *testing.T) {
		cust := uuid.NewString()
		r := &ledgerv1.OpenAccountRequest{Code: "cust:" + cust + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED", CustomerId: cust}
		a := must(e.client.OpenAccount(payments, r))(t)
		b := must(e.client.OpenAccount(payments, r))(t)
		if a.GetId() != b.GetId() || a.GetStatus() != ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE ||
			a.GetBalanceLimit() != ledgerv1.BalanceLimit_BALANCE_LIMIT_NONE {
			t.Fatalf("first %v, second %v", a, b)
		}
		r2 := proto.Clone(r).(*ledgerv1.OpenAccountRequest)
		r2.ProductCode = "wakala_savings"
		_, err := e.client.OpenAccount(payments, r2)
		wantErr(t, err, codes.AlreadyExists, "ACCOUNT_EXISTS")
	})

	t.Run("balances", func(t *testing.T) {
		acct := e.customer(500)
		e.fund(acct, 1000)
		must(e.client.CreateHold(payments, hold("bal-hold-"+acct, acct, e.cards, 300)))(t)
		posted, pending, available := e.balances(acct)
		// available = posted - held + overdraft allowance
		if posted != 1000 || pending != 300 || available != 1000-300+500 {
			t.Fatalf("posted %d pending %d available %d", posted, pending, available)
		}
	})

	t.Run("rules", func(t *testing.T) {
		a, b := e.customer(0), e.customer(0)
		e.fund(a, 100)

		t.Run("insufficient funds", func(t *testing.T) {
			_, err := e.client.Post(payments, transfer(uuid.NewString(), a, b, 200))
			wantErr(t, err, codes.FailedPrecondition, "INSUFFICIENT_FUNDS")
		})
		t.Run("unbalanced", func(t *testing.T) {
			_, err := e.client.Post(payments, &ledgerv1.PostRequest{IdempotencyKey: uuid.NewString(), Code: "transfer",
				Entries: []*ledgerv1.Entry{leg(a, debit, 50), leg(b, credit, 40)}})
			wantErr(t, err, codes.InvalidArgument, "UNBALANCED")
			_, err = e.client.Post(payments, &ledgerv1.PostRequest{IdempotencyKey: uuid.NewString(), Code: "transfer",
				Entries: []*ledgerv1.Entry{leg(a, debit, 50)}})
			wantErr(t, err, codes.InvalidArgument, "UNBALANCED")
		})
		t.Run("currency mismatch", func(t *testing.T) {
			r := transfer(uuid.NewString(), a, b, 10)
			r.Entries[0].Currency, r.Entries[1].Currency = "USD", "USD"
			_, err := e.client.Post(payments, r)
			wantErr(t, err, codes.InvalidArgument, "CURRENCY_MISMATCH")
		})
		t.Run("code not allowed for this service", func(t *testing.T) {
			_, err := e.client.Post(alice, transfer(uuid.NewString(), a, b, 10))
			wantErr(t, err, codes.PermissionDenied, "CODE_NOT_ALLOWED")
		})
		t.Run("code not allowed for this kind", func(t *testing.T) {
			r := hold(uuid.NewString(), a, b, 10)
			r.Code = "transfer"
			_, err := e.client.CreateHold(payments, r)
			wantErr(t, err, codes.PermissionDenied, "CODE_NOT_ALLOWED")
		})
		t.Run("code not allowed for this account class", func(t *testing.T) {
			_, err := e.client.Post(payments, transfer(uuid.NewString(), a, e.aani, 10))
			wantErr(t, err, codes.PermissionDenied, "CODE_NOT_ALLOWED")
		})
		t.Run("account not found", func(t *testing.T) {
			_, err := e.client.Post(payments, transfer(uuid.NewString(), a, uuid.NewString(), 10))
			wantErr(t, err, codes.NotFound, "ACCOUNT_NOT_FOUND")
			_, err = e.client.GetAccount(payments, &ledgerv1.GetAccountRequest{AccountId: uuid.NewString()})
			wantErr(t, err, codes.NotFound, "ACCOUNT_NOT_FOUND")
			_, err = e.client.ListEntries(payments, &ledgerv1.ListEntriesRequest{AccountId: uuid.NewString()})
			wantErr(t, err, codes.NotFound, "ACCOUNT_NOT_FOUND")
		})
		t.Run("counterparty ref", func(t *testing.T) {
			r := transfer(uuid.NewString(), a, b, 10)
			r.CounterpartyRef = "AE070331234567890123456"
			_, err := e.client.Post(payments, r)
			wantErr(t, err, codes.InvalidArgument, "INVALID_COUNTERPARTY_REF")
		})
		t.Run("idempotency key reused", func(t *testing.T) {
			must(e.client.Post(payments, transfer("reuse-1", a, b, 10)))(t)
			_, err := e.client.Post(payments, transfer("reuse-1", a, b, 11))
			wantErr(t, err, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
			// The same key on another RPC is another request.
			_, err = e.client.CreateHold(payments, hold("reuse-1", a, b, 10))
			wantErr(t, err, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
			// Keys are per service: another service may use it.
			if _, err := e.client.Post(alice, transfer("reuse-1", a, b, 10)); ledgererr.Reason(err) != "CODE_NOT_ALLOWED" {
				t.Fatalf("other service: %v", err)
			}
		})
		t.Run("frozen", func(t *testing.T) {
			c := e.customer(0)
			e.fund(c, 100)
			ch := must(e.client.RequestAccountChange(alice, &ledgerv1.RequestAccountChangeRequest{AccountId: c,
				NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_SANCTIONS}))(t)
			if !ch.GetApplied() || ch.GetRequestedBy() != "customers/user:alice" {
				t.Fatalf("freeze = %v", ch)
			}
			_, err := e.client.Post(payments, transfer(uuid.NewString(), c, b, 10))
			wantErr(t, err, codes.FailedPrecondition, "ACCOUNT_NOT_ACTIVE")
			// Inflows are still accepted.
			e.fund(c, 5)
		})
		t.Run("same maker and checker", func(t *testing.T) {
			c := e.customer(0)
			must(e.client.RequestAccountChange(alice, &ledgerv1.RequestAccountChangeRequest{AccountId: c,
				NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_FRAUD}))(t)
			lift := must(e.client.RequestAccountChange(alice, &ledgerv1.RequestAccountChangeRequest{AccountId: c,
				NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_NONE}))(t)
			if lift.GetApplied() {
				t.Fatal("lifting a freeze applied without approval")
			}
			_, err := e.client.ApproveAccountChange(alice, &ledgerv1.ApproveAccountChangeRequest{ChangeId: lift.GetId()})
			wantErr(t, err, codes.PermissionDenied, "SAME_MAKER_AND_CHECKER")
			_, err = e.client.ApproveAccountChange(as("customers", "system:eod"), &ledgerv1.ApproveAccountChangeRequest{ChangeId: lift.GetId()})
			wantErr(t, err, codes.PermissionDenied, "SAME_MAKER_AND_CHECKER")
			ok := must(e.client.ApproveAccountChange(bob, &ledgerv1.ApproveAccountChangeRequest{ChangeId: lift.GetId()}))(t)
			if !ok.GetApplied() || ok.GetApprovedBy() != "customers/user:bob" || ok.GetApprovedAt() == nil {
				t.Fatalf("approved = %v", ok)
			}
			if a := must(e.client.GetAccount(payments, &ledgerv1.GetAccountRequest{AccountId: c}))(t); a.GetStatus() != ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE {
				t.Fatalf("status after approval = %v", a.GetStatus())
			}
			_, err = e.client.ApproveAccountChange(bob, &ledgerv1.ApproveAccountChangeRequest{ChangeId: lift.GetId()})
			wantErr(t, err, codes.FailedPrecondition, "CHANGE_ALREADY_APPROVED")
			_, err = e.client.ApproveAccountChange(bob, &ledgerv1.ApproveAccountChangeRequest{ChangeId: uuid.NewString()})
			wantErr(t, err, codes.NotFound, "CHANGE_NOT_FOUND")
		})
		t.Run("holds", func(t *testing.T) {
			c := e.customer(0)
			e.fund(c, 1000)
			h := must(e.client.CreateHold(payments, hold(uuid.NewString(), c, e.cards, 500)))(t)
			_, err := e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth",
				PendingId: h.GetId(), AmountMinor: 501})
			wantErr(t, err, codes.FailedPrecondition, "AMOUNT_EXCEEDS_HOLD")
			must(e.client.VoidHold(payments, &ledgerv1.VoidHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth", PendingId: h.GetId()}))(t)
			_, err = e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth", PendingId: h.GetId()})
			wantErr(t, err, codes.FailedPrecondition, "HOLD_NOT_OPEN")
			_, err = e.client.VoidHold(payments, &ledgerv1.VoidHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth", PendingId: h.GetId()})
			wantErr(t, err, codes.FailedPrecondition, "HOLD_NOT_OPEN")
			_, err = e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth", PendingId: uuid.NewString()})
			wantErr(t, err, codes.NotFound, "HOLD_NOT_FOUND")
			// A posted transaction is not a hold.
			p := must(e.client.Post(payments, transfer(uuid.NewString(), c, b, 1)))(t)
			_, err = e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth", PendingId: p.GetId()})
			wantErr(t, err, codes.FailedPrecondition, "HOLD_NOT_OPEN")

			// Expired: the ledger's test clock moves past expires_at.
			exp := hold(uuid.NewString(), c, e.cards, 100)
			exp.ExpiresAt = timestamppb.New(time.Now().Add(time.Hour))
			h2 := must(e.client.CreateHold(payments, exp))(t)
			e.exec(`INSERT INTO ledger.test_clock (at) VALUES (now() + interval '2 hours')`)
			_, err = e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth", PendingId: h2.GetId()})
			e.exec(`DELETE FROM ledger.test_clock`)
			wantErr(t, err, codes.FailedPrecondition, "HOLD_NOT_OPEN")
		})
		t.Run("reversal rules", func(t *testing.T) {
			h := must(e.client.CreateHold(payments, hold(uuid.NewString(), a, e.cards, 1)))(t)
			_, err := e.client.Reverse(payments, &ledgerv1.ReverseRequest{IdempotencyKey: uuid.NewString(), Code: "payment_return", ReversesId: h.GetId()})
			wantErr(t, err, codes.FailedPrecondition, "NOT_REVERSIBLE")
			_, err = e.client.Reverse(payments, &ledgerv1.ReverseRequest{IdempotencyKey: uuid.NewString(), Code: "payment_return", ReversesId: uuid.NewString()})
			wantErr(t, err, codes.NotFound, "TRANSACTION_NOT_FOUND")
		})
		t.Run("day closing", func(t *testing.T) {
			e.exec(`UPDATE ledger.business_days SET status = 'closed', closed_at = now() WHERE status = 'open'`)
			r := transfer("day-1", a, b, 1)
			_, err := e.client.Post(payments, r)
			e.exec(`UPDATE ledger.business_days SET status = 'open', closed_at = NULL
			        WHERE business_date = (SELECT max(business_date) FROM ledger.business_days)`)
			wantErr(t, err, codes.Unavailable, "DAY_CLOSING")
			// Nothing was written: the retry with the same key posts.
			got := must(e.client.Post(payments, r))(t)
			if got.GetReplayed() {
				t.Fatal("retry after DAY_CLOSING was a replay")
			}
		})
	})

	t.Run("replay returns the original and writes nothing", func(t *testing.T) {
		a, b := e.customer(0), e.customer(0)
		e.fund(a, 1000)
		r := transfer("replay-1", a, b, 250)
		r.Description, r.ExternalRef, r.CounterpartyRef = "rent", "e2e-77", "AE12****3456"
		first := must(e.client.Post(payments, r))(t)
		txns := e.count(`SELECT count(*) FROM ledger.transactions`)
		entries := e.count(`SELECT count(*) FROM ledger.entries`)
		audit := e.count(`SELECT count(*) FROM ledger.audit_log`)

		r.IdempotencyKey = "replay-1"
		again := must(e.client.Post(payments, r))(t)
		if first.GetReplayed() || !again.GetReplayed() {
			t.Fatalf("replayed flags: first %v, again %v", first.GetReplayed(), again.GetReplayed())
		}
		again.Replayed = false
		if !proto.Equal(first, again) {
			t.Fatalf("replay differs:\nfirst %v\nagain %v", first, again)
		}
		if e.count(`SELECT count(*) FROM ledger.transactions`) != txns ||
			e.count(`SELECT count(*) FROM ledger.entries`) != entries ||
			e.count(`SELECT count(*) FROM ledger.audit_log`) != audit {
			t.Fatal("replay wrote rows")
		}
		if posted, _, _ := e.balances(b); posted != 250 {
			t.Fatalf("b posted = %d, want 250", posted)
		}
	})

	t.Run("concurrent identical posts record one transaction", func(t *testing.T) {
		a, b := e.customer(0), e.customer(0)
		e.fund(a, 1000)
		const n = 8
		results := make([]*ledgerv1.Transaction, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results[i], errs[i] = e.client.Post(payments, transfer("race-1", a, b, 100))
			}()
		}
		close(start)
		wg.Wait()
		fresh := 0
		for i := range n {
			if errs[i] != nil {
				t.Fatalf("call %d: %v", i, errs[i])
			}
			if !results[i].GetReplayed() {
				fresh++
			}
			r := proto.Clone(results[i]).(*ledgerv1.Transaction)
			r.Replayed = results[0].GetReplayed()
			if !proto.Equal(r, results[0]) {
				t.Fatalf("call %d got a different result:\n%v\n%v", i, r, results[0])
			}
		}
		if fresh != 1 {
			t.Fatalf("%d calls were not replays, want 1", fresh)
		}
		if got := e.count(`SELECT count(*) FROM ledger.transactions WHERE idempotency_key = 'race-1'`); got != 1 {
			t.Fatalf("%d transactions recorded", got)
		}
		if posted, _, _ := e.balances(a); posted != 900 {
			t.Fatalf("a posted = %d, want 900", posted)
		}
	})

	t.Run("concurrent identical settles record one settlement", func(t *testing.T) {
		a := e.customer(0)
		e.fund(a, 1000)
		h := must(e.client.CreateHold(payments, hold(uuid.NewString(), a, e.cards, 600)))(t)
		const n = 6
		results := make([]*ledgerv1.Transaction, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results[i], errs[i] = e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{
					IdempotencyKey: "settle-race-1", Code: "card_auth", PendingId: h.GetId(), AmountMinor: 200})
			}()
		}
		close(start)
		wg.Wait()
		for i := range n {
			if errs[i] != nil {
				t.Fatalf("call %d: %v", i, errs[i])
			}
			if results[i].GetId() != results[0].GetId() {
				t.Fatalf("call %d settled as %s, call 0 as %s", i, results[i].GetId(), results[0].GetId())
			}
		}
		if posted, pending, _ := e.balances(a); posted != 800 || pending != 0 {
			t.Fatalf("posted %d pending %d, want 800 and 0", posted, pending)
		}
	})

	t.Run("partial settle", func(t *testing.T) {
		a := e.customer(0)
		e.fund(a, 1000)
		h := must(e.client.CreateHold(payments, hold(uuid.NewString(), a, e.cards, 700)))(t)
		s := must(e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(),
			Code: "card_auth", PendingId: h.GetId(), AmountMinor: 450}))(t)
		if s.GetKind() != ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING || s.GetPendingId() != h.GetId() || len(s.GetEntries()) != 2 {
			t.Fatalf("settle = %v", s)
		}
		for _, en := range s.GetEntries() {
			if en.GetAmountMinor() != 450 {
				t.Fatalf("entry %v, want 450", en)
			}
		}
		// 450 moved, the other 250 released.
		if posted, pending, available := e.balances(a); posted != 550 || pending != 0 || available != 550 {
			t.Fatalf("posted %d pending %d available %d", posted, pending, available)
		}

		// Partial needs exactly one debit and one credit leg.
		b := e.customer(0)
		three := must(e.client.CreateHold(payments, &ledgerv1.CreateHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth",
			Entries: []*ledgerv1.Entry{leg(a, debit, 100), leg(e.cards, credit, 60), leg(b, credit, 40)}}))(t)
		_, err := e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(),
			Code: "card_auth", PendingId: three.GetId(), AmountMinor: 50})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		full := must(e.client.SettleHold(payments, &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(),
			Code: "card_auth", PendingId: three.GetId()}))(t)
		if len(full.GetEntries()) != 3 {
			t.Fatalf("full settle of three legs = %v", full)
		}
	})

	t.Run("reverse", func(t *testing.T) {
		a, b := e.customer(0), e.customer(0)
		e.fund(a, 1000)
		orig := must(e.client.Post(payments, transfer(uuid.NewString(), a, b, 300)))(t)
		rev := must(e.client.Reverse(payments, &ledgerv1.ReverseRequest{IdempotencyKey: "rev-1", Code: "transfer",
			ReversesId: orig.GetId(), Description: "reversal"}))(t)
		if rev.GetReversesId() != orig.GetId() || rev.GetKind() != ledgerv1.TransactionKind_TRANSACTION_KIND_POSTED || len(rev.GetEntries()) != 2 {
			t.Fatalf("reversal = %v", rev)
		}
		for i, en := range rev.GetEntries() {
			o := orig.GetEntries()[i]
			if en.GetAccountId() != o.GetAccountId() || en.GetAmountMinor() != o.GetAmountMinor() || en.GetSide() == o.GetSide() {
				t.Fatalf("entry %d = %v, original %v", i, en, o)
			}
		}
		if pa, _, _ := e.balances(a); pa != 1000 {
			t.Fatalf("a = %d after reversal, want 1000", pa)
		}
		if pb, _, _ := e.balances(b); pb != 0 {
			t.Fatalf("b = %d after reversal, want 0", pb)
		}
		replay := must(e.client.Reverse(payments, &ledgerv1.ReverseRequest{IdempotencyKey: "rev-1", Code: "transfer",
			ReversesId: orig.GetId(), Description: "reversal"}))(t)
		if !replay.GetReplayed() || replay.GetId() != rev.GetId() {
			t.Fatalf("replayed reversal = %v", replay)
		}
		_, err := e.client.Reverse(payments, &ledgerv1.ReverseRequest{IdempotencyKey: uuid.NewString(), Code: "transfer", ReversesId: orig.GetId()})
		wantErr(t, err, codes.FailedPrecondition, "ALREADY_REVERSED")
	})

	t.Run("list entries pages", func(t *testing.T) {
		a := e.customer(0)
		for range 5 {
			e.fund(a, 10)
		}
		var seen []string
		tok := ""
		pages := 0
		for {
			resp := must(e.client.ListEntries(payments, &ledgerv1.ListEntriesRequest{AccountId: a, PageSize: 2, PageToken: tok}))(t)
			pages++
			for _, it := range resp.GetItems() {
				seen = append(seen, it.GetTransactionId())
				if it.GetCode() != "payment_in" || it.GetEntry().GetAccountId() != a || it.GetPostedAt() == nil {
					t.Fatalf("item = %v", it)
				}
			}
			if tok = resp.GetNextPageToken(); tok == "" {
				break
			}
			if pages > 5 {
				t.Fatal("paging does not end")
			}
		}
		if pages != 3 || len(seen) != 5 {
			t.Fatalf("pages %d, items %d; want 3 and 5", pages, len(seen))
		}
		uniq := map[string]bool{}
		for _, id := range seen {
			uniq[id] = true
		}
		if len(uniq) != 5 {
			t.Fatalf("duplicates across pages: %v", seen)
		}
		// UUIDv7 ids sort by time: newest first means descending.
		for i := 1; i < len(seen); i++ {
			if seen[i] >= seen[i-1] {
				t.Fatalf("not newest first: %v", seen)
			}
		}
		first := must(e.client.ListEntries(payments, &ledgerv1.ListEntriesRequest{AccountId: a, PageSize: 2}))(t)
		_, err := e.client.ListEntries(payments, &ledgerv1.ListEntriesRequest{AccountId: e.customer(0), PageToken: first.GetNextPageToken()})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
	})
}
