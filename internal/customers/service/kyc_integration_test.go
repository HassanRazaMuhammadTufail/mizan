package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	ledgerstore "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
)

// crashLedger wraps the real ledger client and fails once, after the ledger
// has opened the account, to model a crash between the ledger call and the
// link being recorded.
type crashLedger struct {
	Ledger               // the real client; the screening calls pass straight through
	crashes atomic.Int32 // calls still to fail after the real call
	calls   atomic.Int32
}

func (c *crashLedger) OpenCustomerAccount(ctx context.Context, id uuid.UUID, cur, prod string) (uuid.UUID, error) {
	c.calls.Add(1)
	acc, err := c.Ledger.OpenCustomerAccount(ctx, id, cur, prod)
	if err == nil && c.crashes.Add(-1) >= 0 {
		return uuid.Nil, errors.New("injected crash after the ledger call")
	}
	return acc, err
}

type kycEnv struct {
	d      customerstest.DB
	ldb    ledgertest.DB
	svc    *Service
	client customersv1.CustomerServiceClient
	ledger *crashLedger
	lraw   ledgerv1.LedgerServiceClient // the real ledger, for fixtures and for what the ledger refuses
	mock   MockIDVerifier
	logs   *logging.Capture // every line the service logs, through the production logger
	clock  atomic.Pointer[time.Time]
	n      atomic.Int64
}

func (e *kycEnv) as(svc, actor string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), ServiceHeader, svc, ActorHeader, actor)
}

func newKycEnv(t *testing.T) *kycEnv {
	t.Helper()
	e := &kycEnv{d: customerstest.New(t), ldb: ledgertest.New(t), mock: MockIDVerifier{Reject: map[uuid.UUID]string{}}}
	ctx := context.Background()

	lsrv := ledgersvc.NewGRPCServer(ledgersvc.New(ledgerstore.New(e.ldb.App), ledgersvc.MetadataIdentity{}, slog.New(slog.DiscardHandler)),
		ledgersvc.ServerOptions{Logger: slog.New(slog.DiscardHandler)})
	lln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = lsrv.Serve(lln) }()
	t.Cleanup(func() { lsrv.Stop(ctx) })
	lc, conn, err := ledgerclient.Dial(lln.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	e.ledger = &crashLedger{Ledger: lc}
	e.lraw = ledgerv1.NewLedgerServiceClient(conn)

	keys := customerstest.NewFakeKeys()
	ciph, err := envelope.New(keys)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(e.d.App)
	if err != nil {
		t.Fatal(err)
	}
	var log *slog.Logger
	log, e.logs = logging.NewCapture("customers")
	e.svc, err = New(Deps{Store: st, Kyc: st, Screening: st, Changes: st, Pii: st, Lists: testLists(t), Ledger: e.ledger, Verifier: e.mock, Sealer: ciph, Hasher: keys,
		Identity: MetadataIdentity{}, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.now = func() time.Time {
		if p := e.clock.Load(); p != nil {
			return *p
		}
		return time.Now()
	}
	srv := NewGRPCServer(e.svc, ServerOptions{Policy: CustomersPolicy(), Caller: MetadataService, Logger: log})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Stop(ctx) })
	cconn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cconn.Close() })
	e.client = customersv1.NewCustomerServiceClient(cconn)
	return e
}

// newCustomer creates a customer with a fresh Emirates ID number.
func (e *kycEnv) newCustomer(t *testing.T) uuid.UUID {
	t.Helper()
	n := e.n.Add(1)
	req := validRequest(fmt.Sprintf("create-%d", n))
	req.EmiratesId = fmt.Sprintf("784-1990-%07d-1", n)
	r, err := e.client.CreateCustomer(e.as(Prove, "system:prove"), req)
	if err != nil {
		t.Fatal(err)
	}
	return uuid.MustParse(r.GetCustomer().GetId())
}

func (e *kycEnv) submit(key string, cid uuid.UUID, expires *date.Date) (*customersv1.SubmitKycResponse, error) {
	return e.client.SubmitKyc(e.as(Prove, "system:prove"), &customersv1.SubmitKycRequest{
		IdempotencyKey: key, CustomerId: cid.String(), Method: customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK,
		DocumentExpiresOn: expires})
}

func inYears(n int) *date.Date {
	t := time.Now().AddDate(n, 0, 0)
	return &date.Date{Year: int32(t.Year()), Month: int32(t.Month()), Day: int32(t.Day())} //nolint:gosec // calendar fields
}

func (e *kycEnv) ledgerAccounts(t *testing.T, cid uuid.UUID) int {
	t.Helper()
	var n int
	if err := e.ldb.Owner.QueryRow(context.Background(), `SELECT count(*) FROM ledger.accounts WHERE customer_id = $1`, cid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *kycEnv) links(t *testing.T, cid uuid.UUID) int {
	t.Helper()
	var n int
	if err := e.d.Super.QueryRow(context.Background(), `SELECT count(*) FROM customers.customer_accounts WHERE customer_id = $1`, cid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOnboardingAndKyc(t *testing.T) {
	e := newKycEnv(t)
	ctx := context.Background()

	t.Run("limits are the basic tier's before KYC", func(t *testing.T) {
		cid := e.newCustomer(t)
		r, err := e.client.GetCustomerLimits(e.as(Payments, "system:payments"), &customersv1.GetCustomerLimitsRequest{CustomerId: cid.String()})
		if err != nil || r.GetTier() != "basic" || len(r.GetLimits()) != 4 {
			t.Fatalf("%v %v", r, err)
		}
		for _, l := range r.GetLimits() {
			if l.GetKind() == customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT && l.GetAmountMinor() != 500000 {
				t.Fatalf("basic single payment %d", l.GetAmountMinor())
			}
		}
		s, err := e.client.GetKycStatus(e.as(Payments, "system:payments"), &customersv1.GetKycStatusRequest{CustomerId: cid.String()})
		if err != nil || s.GetState() != customersv1.KycState_KYC_STATE_NOT_SUBMITTED || len(s.GetAccounts()) != 0 {
			t.Fatalf("%v %v", s, err)
		}
	})

	var verified uuid.UUID
	t.Run("verification activates, raises the tier, opens one account with a valid IBAN", func(t *testing.T) {
		verified = e.newCustomer(t)
		r, err := e.submit("kyc-a", verified, inYears(3))
		if err != nil {
			t.Fatal(err)
		}
		if r.GetRecord().GetState() != customersv1.KycState_KYC_STATE_VERIFIED || len(r.GetAccounts()) != 1 || r.GetReplayed() {
			t.Fatalf("%v", r)
		}
		if e.ledgerAccounts(t, verified) != 1 || e.links(t, verified) != 1 {
			t.Fatal("want one ledger account and one link")
		}
		var ib, tier, status string
		var ledgerID uuid.UUID
		if err := e.d.Super.QueryRow(ctx, `SELECT a.iban, a.ledger_account_id, c.tier, c.status::text FROM customers.customer_accounts a
			JOIN customers.customers c ON c.id = a.customer_id WHERE a.customer_id = $1`, verified).Scan(&ib, &ledgerID, &tier, &status); err != nil {
			t.Fatal(err)
		}
		if tier != "standard" || status != "active" {
			t.Fatalf("tier %s status %s", tier, status)
		}
		parsed, err := iban.Parse(ib)
		if err != nil || parsed.BankCode() != iban.MizanBankCode || len(ib) != 23 {
			t.Fatalf("iban %v", err)
		}
		var code string
		if err := e.ldb.Owner.QueryRow(ctx, `SELECT code FROM ledger.accounts WHERE id = $1`, ledgerID).Scan(&code); err != nil || code != "cust:"+verified.String()+":AED" {
			t.Fatalf("ledger account code %q %v", code, err)
		}
		l, err := e.client.GetCustomerLimits(e.as(Console, "user:staff-7"), &customersv1.GetCustomerLimitsRequest{CustomerId: verified.String()})
		if err != nil || l.GetTier() != "standard" {
			t.Fatalf("%v %v", l, err)
		}
		for _, x := range l.GetLimits() {
			if x.GetKind() == customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT && x.GetAmountMinor() != 5000000 {
				t.Fatalf("standard single payment %d", x.GetAmountMinor())
			}
		}
		if got := r.GetAccounts()[0].GetIbanMasked(); got != parsed.Masked() {
			t.Fatalf("masked %q", got)
		}
	})

	t.Run("replay returns the record and opens nothing more", func(t *testing.T) {
		r, err := e.submit("kyc-a", verified, inYears(3))
		if err != nil || !r.GetReplayed() || len(r.GetAccounts()) != 1 || e.ledgerAccounts(t, verified) != 1 {
			t.Fatalf("%v %v", r, err)
		}
		_, err = e.submit("kyc-a", verified, inYears(4))
		wantStatus(t, err, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
		_, err = e.submit("kyc-b", verified, inYears(3))
		wantStatus(t, err, codes.FailedPrecondition, "KYC_ALREADY_OPEN")
	})

	t.Run("concurrent retries of one submission open exactly one account", func(t *testing.T) {
		cid := e.newCustomer(t)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if _, err := e.submit("kyc-race", cid, inYears(2)); err != nil {
					t.Errorf("submit: %v", err)
				}
			})
		}
		wg.Wait()
		if e.ledgerAccounts(t, cid) != 1 || e.links(t, cid) != 1 {
			t.Fatalf("ledger accounts %d, links %d", e.ledgerAccounts(t, cid), e.links(t, cid))
		}
	})

	t.Run("concurrent submissions with different keys: one record wins", func(t *testing.T) {
		cid := e.newCustomer(t)
		var wg sync.WaitGroup
		var ok atomic.Int32
		for i := range 5 {
			wg.Go(func() {
				if _, err := e.submit(fmt.Sprintf("kyc-multi-%d", i), cid, inYears(2)); err == nil {
					ok.Add(1)
				}
			})
		}
		wg.Wait()
		if ok.Load() < 1 || e.ledgerAccounts(t, cid) != 1 || e.links(t, cid) != 1 {
			t.Fatalf("ok %d accounts %d links %d", ok.Load(), e.ledgerAccounts(t, cid), e.links(t, cid))
		}
	})

	t.Run("crash after the ledger call: a retry finishes it, still one account", func(t *testing.T) {
		cid := e.newCustomer(t)
		e.ledger.crashes.Store(1)
		_, err := e.submit("kyc-crash", cid, inYears(2))
		if err == nil {
			t.Fatal("expected the injected failure")
		}
		// Durable state after the crash: verified and active, ledger account
		// open, no link.
		var state, status string
		_ = e.d.Super.QueryRow(ctx, `SELECT k.state::text, c.status::text FROM customers.kyc_records k
			JOIN customers.customers c ON c.id = k.customer_id WHERE c.id = $1`, cid).Scan(&state, &status)
		if state != "verified" || status != "active" || e.ledgerAccounts(t, cid) != 1 || e.links(t, cid) != 0 {
			t.Fatalf("after crash: %s %s ledger %d links %d", state, status, e.ledgerAccounts(t, cid), e.links(t, cid))
		}
		r, err := e.submit("kyc-crash", cid, inYears(2))
		if err != nil || !r.GetReplayed() || len(r.GetAccounts()) != 1 || e.ledgerAccounts(t, cid) != 1 || e.links(t, cid) != 1 {
			t.Fatalf("retry: %v %v", r, err)
		}
	})

	t.Run("crash, then the reconciler finishes it", func(t *testing.T) {
		cid := e.newCustomer(t)
		e.ledger.crashes.Store(1)
		if _, err := e.submit("kyc-crash2", cid, inYears(2)); err == nil {
			t.Fatal("expected the injected failure")
		}
		n, err := e.svc.CompleteAccountOpenings(ctx)
		if err != nil || n < 1 || e.ledgerAccounts(t, cid) != 1 || e.links(t, cid) != 1 {
			t.Fatalf("reconcile: %d %v; accounts %d links %d", n, err, e.ledgerAccounts(t, cid), e.links(t, cid))
		}
		if n, err := e.svc.CompleteAccountOpenings(ctx); err != nil || n != 0 {
			t.Fatalf("second pass: %d %v", n, err)
		}
	})

	t.Run("rejection, then a new submission is allowed", func(t *testing.T) {
		cid := e.newCustomer(t)
		e.mock.Reject[cid] = "document_unreadable"
		r, err := e.submit("kyc-rej", cid, inYears(2))
		if err != nil || r.GetRecord().GetState() != customersv1.KycState_KYC_STATE_REJECTED ||
			r.GetRecord().GetRejectionReason() != "document_unreadable" || len(r.GetAccounts()) != 0 {
			t.Fatalf("%v %v", r, err)
		}
		if e.ledgerAccounts(t, cid) != 0 {
			t.Fatal("rejected customer got a ledger account")
		}
		delete(e.mock.Reject, cid)
		r, err = e.submit("kyc-rej-2", cid, inYears(2))
		if err != nil || r.GetRecord().GetState() != customersv1.KycState_KYC_STATE_VERIFIED || e.ledgerAccounts(t, cid) != 1 {
			t.Fatalf("%v %v", r, err)
		}
	})

	t.Run("an expired document is rejected by the mock", func(t *testing.T) {
		cid := e.newCustomer(t)
		r, err := e.submit("kyc-old", cid, inYears(-1))
		if err != nil || r.GetRecord().GetRejectionReason() != "document_expired" {
			t.Fatalf("%v %v", r, err)
		}
	})

	t.Run("ledger down: error, then retry succeeds", func(t *testing.T) {
		cid := e.newCustomer(t)
		bad := e.svc.ledger
		e.svc.ledger = failingLedger{}
		_, err := e.submit("kyc-down", cid, inYears(2))
		e.svc.ledger = bad
		wantStatus(t, err, codes.Unavailable, "LEDGER_UNAVAILABLE")
		if r, err := e.submit("kyc-down", cid, inYears(2)); err != nil || len(r.GetAccounts()) != 1 {
			t.Fatalf("%v %v", r, err)
		}
	})

	t.Run("IBANs are unique and valid", func(t *testing.T) {
		rows, err := e.d.Super.Query(ctx, `SELECT iban FROM customers.customer_accounts`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		seen := map[string]bool{}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			if _, err := iban.Parse(s); err != nil || seen[s] {
				t.Fatalf("iban %q: %v dup=%v", s, err, seen[s])
			}
			seen[s] = true
		}
		if len(seen) < 5 {
			t.Fatalf("only %d ibans", len(seen))
		}
	})

	t.Run("transitions: the database refuses what the table does not allow", func(t *testing.T) {
		// Driven through the store as the app role, row by row.
		st, _ := store.New(e.d.App)
		sys := e.svc.system("system:test")
		for _, c := range []struct {
			from, to string
			ok       bool
		}{
			{"pending", "verified", true}, {"pending", "rejected", true}, {"pending", "expired", true},
			{"verified", "expired", true}, {"verified", "pending", false}, {"verified", "rejected", false},
			{"rejected", "verified", false}, {"rejected", "pending", false},
			{"expired", "verified", false}, {"expired", "pending", false},
		} {
			cid := e.newCustomer(t)
			rec, err := st.InsertKyc(ctx, sys, store.NewKyc{ID: uuid.Must(uuid.NewV7()), CustomerID: cid,
				DocumentExpiresOn: time.Now().AddDate(1, 0, 0), IdempotencyKey: "t-" + cid.String(), RequestHash: make([]byte, 32)})
			if err != nil {
				t.Fatal(err)
			}
			// Walk to c.from with legal moves, as the owner would see it.
			path := map[string][]string{"pending": nil, "verified": {"verified"}, "rejected": {"rejected"}, "expired": {"expired"}}[c.from]
			for _, p := range path {
				if _, err := e.d.App.Exec(ctx, walkSQL(p), rec.ID); err != nil {
					t.Fatalf("walk to %s: %v", p, err)
				}
			}
			_, err = e.d.App.Exec(ctx, walkSQL(c.to), rec.ID)
			if c.ok != (err == nil) {
				t.Errorf("%s -> %s: allowed=%v err=%v", c.from, c.to, c.ok, err)
			}
		}
	})

	t.Run("past its expiry before the expiry worker runs: answered as expired, as the originator read does", func(t *testing.T) {
		cid := e.newCustomer(t)
		r, err := e.submit("kyc-lapse", cid, inYears(1))
		if err != nil || r.GetRecord().GetState() != customersv1.KycState_KYC_STATE_VERIFIED {
			t.Fatalf("%v %v", r, err)
		}
		expires := r.GetRecord().GetExpiresAt().AsTime()
		status := func() *customersv1.GetKycStatusResponse {
			t.Helper()
			s, err := e.client.GetKycStatus(e.as(Payments, "system:payments"), &customersv1.GetKycStatusRequest{CustomerId: cid.String()})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		// Just before: verified.
		before := expires.Add(-time.Second)
		e.clock.Store(&before)
		if s := status(); s.GetState() != customersv1.KycState_KYC_STATE_VERIFIED {
			t.Fatalf("a second before its expiry: %v", s.GetState())
		}
		// At its expiry, nothing stored has changed yet (no worker pass).
		e.clock.Store(&expires)
		defer e.clock.Store(nil)
		s := status()
		if s.GetState() != customersv1.KycState_KYC_STATE_EXPIRED || s.GetLatest().GetState() != customersv1.KycState_KYC_STATE_EXPIRED ||
			s.GetCustomerStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE {
			t.Fatalf("at its expiry: %v, record %v, customer %v; want expired, expired, still active (the worker suspends)",
				s.GetState(), s.GetLatest().GetState(), s.GetCustomerStatus())
		}
		var stored string
		if err := e.d.Super.QueryRow(ctx, `SELECT state::text FROM customers.kyc_records WHERE customer_id = $1`, cid).Scan(&stored); err != nil || stored != "verified" {
			t.Fatalf("stored %q, %v: the read must not change the record", stored, err)
		}
	})

	t.Run("expiry worker: verified past its document date becomes expired, customer suspended", func(t *testing.T) {
		cid := e.newCustomer(t)
		if _, err := e.submit("kyc-exp", cid, inYears(1)); err != nil {
			t.Fatal(err)
		}
		if n, err := e.svc.ExpireKyc(ctx); err != nil || n != 0 {
			t.Fatalf("early pass expired %d: %v", n, err)
		}
		future := time.Now().AddDate(1, 0, 5)
		e.clock.Store(&future)
		defer e.clock.Store(nil)
		n, err := e.svc.ExpireKyc(ctx)
		if err != nil || n < 1 {
			t.Fatalf("expired %d: %v", n, err)
		}
		s, err := e.client.GetKycStatus(e.as(Payments, "system:payments"), &customersv1.GetKycStatusRequest{CustomerId: cid.String()})
		if err != nil || s.GetState() != customersv1.KycState_KYC_STATE_EXPIRED ||
			s.GetCustomerStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED || len(s.GetAccounts()) != 1 {
			t.Fatalf("%v %v", s, err)
		}
		if n, _ := e.svc.ExpireKyc(ctx); n != 0 {
			t.Fatalf("second pass expired %d", n)
		}
		// Renewal: a new record may be submitted and reactivates the customer.
		e.clock.Store(nil)
		r, err := e.submit("kyc-exp-renew", cid, inYears(3))
		if err != nil || r.GetRecord().GetState() != customersv1.KycState_KYC_STATE_VERIFIED || e.ledgerAccounts(t, cid) != 1 {
			t.Fatalf("renew: %v %v", r, err)
		}
	})

	t.Run("limits per tier", func(t *testing.T) {
		cid := e.newCustomer(t)
		if _, err := e.d.Super.Exec(ctx, `UPDATE customers.customers SET tier = 'premium' WHERE id = $1`, cid); err != nil {
			t.Fatal(err)
		}
		l, err := e.client.GetCustomerLimits(e.as(Prove, "system:prove"), &customersv1.GetCustomerLimitsRequest{CustomerId: cid.String()})
		if err != nil || l.GetTier() != "premium" {
			t.Fatalf("%v %v", l, err)
		}
		for _, x := range l.GetLimits() {
			if x.GetKind() == customersv1.LimitKind_LIMIT_KIND_MAX_BALANCE && x.GetAmountMinor() != 1000000000 {
				t.Fatalf("premium max balance %d", x.GetAmountMinor())
			}
		}
	})

	t.Run("refusals per policy and validation", func(t *testing.T) {
		cid := e.newCustomer(t)
		_, err := e.client.SubmitKyc(e.as(Payments, "system:payments"), &customersv1.SubmitKycRequest{CustomerId: cid.String()})
		wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		_, err = e.client.GetKycStatus(e.as(Prove, "system:prove"), &customersv1.GetKycStatusRequest{CustomerId: cid.String()})
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.client.GetCustomerLimits(e.as(AML, "system:aml"), &customersv1.GetCustomerLimitsRequest{CustomerId: cid.String()})
		wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		_, err = e.submit("kyc-nf", uuid.New(), inYears(2))
		wantStatus(t, err, codes.NotFound, "CUSTOMER_NOT_FOUND")
		_, err = e.submit("kyc-nodate", cid, nil)
		wantStatus(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.submit("bad key!", cid, inYears(2))
		wantStatus(t, err, codes.InvalidArgument, "INVALID_REQUEST")
	})

	t.Run("audit chain verifies and holds no PII", func(t *testing.T) {
		problems, err := audit.Verify(ctx, e.d.Auditor, "customers")
		if err != nil || len(problems) != 0 {
			t.Fatalf("%v %v", problems, err)
		}
		for _, action := range []string{"kyc.submitted", "kyc.verified", "kyc.rejected", "kyc.expired", "customer.activated", "customer.suspended", "customer.account_opened"} {
			var n int
			if err := e.d.Super.QueryRow(ctx, `SELECT count(*) FROM customers.audit_log WHERE action = $1`, action).Scan(&n); err != nil || n == 0 {
				t.Errorf("no audit rows for %s (%v)", action, err)
			}
		}
		var all string
		if err := e.d.Super.QueryRow(ctx, `SELECT coalesce(string_agg(subject || details::text, ' '), '') FROM customers.audit_log`).Scan(&all); err != nil {
			t.Fatal(err)
		}
		assertNoPII(t, all)
		var ibans int
		_ = e.d.Super.QueryRow(ctx, `SELECT count(*) FROM customers.audit_log l JOIN customers.customer_accounts a ON l.details::text LIKE '%' || a.iban || '%'`).Scan(&ibans)
		if ibans != 0 {
			t.Fatal("an IBAN is in the audit log")
		}
		assertNoPII(t, e.logs.String())
	})
}

func unavailable() error { return status.Error(codes.Unavailable, "down") }

func walkSQL(to string) string {
	switch to {
	case "verified":
		return `UPDATE customers.kyc_records SET state='verified', decided_at=now(), decided_by='system:t', expires_at=now()+interval '1 day' WHERE id=$1`
	case "rejected":
		return `UPDATE customers.kyc_records SET state='rejected', decided_at=now(), decided_by='system:t', rejection_reason='x' WHERE id=$1`
	case "expired":
		return `UPDATE customers.kyc_records SET state='expired', decided_at=coalesce(decided_at, now()), decided_by=coalesce(decided_by, 'system:t') WHERE id=$1`
	}
	return `UPDATE customers.kyc_records SET state='pending' WHERE id=$1`
}

type failingLedger struct{ nopLedger }

func (failingLedger) OpenCustomerAccount(context.Context, uuid.UUID, string, string) (uuid.UUID, error) {
	return uuid.Nil, unavailable()
}
