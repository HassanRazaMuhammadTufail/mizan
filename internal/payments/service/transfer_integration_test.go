package service

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	custledger "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	customerssvc "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/service"
	customersstore "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	ledgerstore "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken/usertokentest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// crashLedger wraps the real ledger client and, while crashes is positive,
// fails a posting after the ledger has made it: a crash (or a lost reply)
// between the ledger call and the payment recording it.
type crashLedger struct {
	Ledger
	crashes atomic.Int32
}

func (c *crashLedger) PostTransfer(ctx context.Context, actor string, t ledgerclient.Transfer) (uuid.UUID, error) {
	id, err := c.Ledger.PostTransfer(ctx, actor, t)
	if err == nil && c.crashes.Add(-1) >= 0 {
		return uuid.Nil, status.Error(codes.Unavailable, "injected crash after the ledger posted")
	}
	return id, err
}

const testLease = 2 * time.Minute

type env struct {
	ldb        ledgertest.DB
	cdb        customerstest.DB
	pdb        paymentstest.DB
	svc        *Service
	client     paymentsv1.PaymentServiceClient
	customers  customersv1.CustomerServiceClient
	ledger     ledgerv1.LedgerServiceClient
	crash      *crashLedger
	logs       *syncBuffer
	settlement string
	n          atomic.Int64
	// crashAt names the saga point the next payment stops at, as if the
	// process died there; "" for none. It fires once.
	crashAt atomic.Pointer[string]
	// originators wraps the customers client in outbound tests.
	originators *originatorSwitch
	// Outbound only (newOutboundEnv).
	store *store.Store
	rail  *railEnv
	// Inbound: make the account lookup, or the rail's pacs.004 endpoint,
	// unreachable while set.
	lookupDown, returnsDown atomic.Bool
	// fraud is the service's fraud decider: the default rules unless a
	// test switches them (useFraud).
	fraud *switchDecider
}

// switchDecider is the fraud.Decider the test services use: def, or the
// decider a test switched to for its duration.
type switchDecider struct {
	def fraud.Decider
	cur atomic.Pointer[fraud.Decider]
}

func (s *switchDecider) Decide(ctx context.Context, p fraud.PaymentContext) (fraud.Decision, error) {
	if d := s.cur.Load(); d != nil {
		return (*d).Decide(ctx, p)
	}
	return s.def.Decide(ctx, p)
}

// fraudEngine is the fraud engine with cfg over the payments database.
func (e *env) fraudEngine(t *testing.T, cfg fraud.Config) fraud.Decider {
	t.Helper()
	eng, err := fraud.New(cfg, NewFraudHistory(e.store, cfg.MaxHistory))
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

// useFraud switches the service to d until the test ends.
func (e *env) useFraud(t *testing.T, d fraud.Decider) {
	t.Helper()
	e.fraud.cur.Store(&d)
	t.Cleanup(func() { e.fraud.cur.Store(nil) })
}

// useFraudRules switches the service to the default rules changed by edit
// until the test ends.
func (e *env) useFraudRules(t *testing.T, edit func(*fraud.Config)) {
	t.Helper()
	cfg := fraud.DefaultConfig()
	edit(&cfg)
	e.useFraud(t, e.fraudEngine(t, cfg))
}

func (e *env) crashPoint(point string) bool {
	p := e.crashAt.Load()
	if p == nil || *p != point {
		return false
	}
	return e.crashAt.CompareAndSwap(p, nil)
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func dial(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// newEnv runs the real ledger and the real customers service in process,
// each on its own migrated Postgres, with their per-RPC policies, and the
// payments service over gRPC with its policy, all as their app roles.
func newEnv(t *testing.T, opts ...func(*env, *Deps)) *env { return newEnvTraced(t, nil, opts...) }

// newEnvTraced is newEnv with tracing: the payments server and its ledger
// and customers connections use tp as cmd/payments does (a nil tp traces
// nothing).
func newEnvTraced(t *testing.T, tp *otel.Provider, opts ...func(*env, *Deps)) *env {
	t.Helper()
	e := &env{ldb: ledgertest.New(t), cdb: customerstest.New(t), pdb: paymentstest.New(t), logs: &syncBuffer{}}
	ctx := context.Background()
	quiet := slog.New(slog.DiscardHandler)

	// Ledger.
	lsrv := ledgersvc.NewGRPCServer(ledgersvc.New(ledgerstore.New(e.ldb.App), ledgersvc.MetadataIdentity{}, quiet),
		ledgersvc.ServerOptions{Policy: ledgersvc.LedgerPolicy(), Caller: ledgersvc.MetadataService, Logger: quiet})
	lln := listen(t)
	go func() { _ = lsrv.Serve(lln) }()
	t.Cleanup(func() { lsrv.Stop(ctx) })
	e.ledger = ledgerv1.NewLedgerServiceClient(dial(t, lln.Addr().String()))

	// Customers, opening accounts in that ledger.
	cl, cconn, err := custledger.Dial(lln.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cconn.Close() })
	keys := customerstest.NewFakeKeys()
	ciph, err := envelope.New(keys)
	if err != nil {
		t.Fatal(err)
	}
	cst, err := customersstore.New(e.cdb.App)
	if err != nil {
		t.Fatal(err)
	}
	listDir := filepath.Join(customerstest.RepoRoot(t), "internal", "screening", "testdata")
	lists, err := customerssvc.LoadLists(customerssvc.ListFiles{UN: filepath.Join(listDir, "un_list.xml"),
		PEP: filepath.Join(listDir, "pep.csv")}, screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	csvc, err := customerssvc.New(customerssvc.Deps{Store: cst, Kyc: cst, Screening: cst, Changes: cst, Pii: cst, Lists: lists, Ledger: cl,
		Verifier: customerssvc.MockIDVerifier{},
		Sealer:   ciph, Hasher: keys, Identity: customerssvc.MetadataIdentity{CustomerTokens: testIDP.Verifier(testIssuer)}, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	csrv := customerssvc.NewGRPCServer(csvc, customerssvc.ServerOptions{Policy: customerssvc.CustomersPolicy(),
		Caller: customerssvc.MetadataService, Logger: quiet})
	cln := listen(t)
	go func() { _ = csrv.Serve(cln) }()
	t.Cleanup(func() { csrv.Stop(ctx) })
	e.customers = customersv1.NewCustomerServiceClient(dial(t, cln.Addr().String()))

	a, err := e.ledger.OpenAccount(callAs("prove", "system:test", ""), &ledgerv1.OpenAccountRequest{
		Code: "settlement:test-aani:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"})
	if err != nil {
		t.Fatal(err)
	}
	e.settlement = a.GetId()

	// Payments.
	pl, pconn, err := ledgerclient.Dial(lln.Addr().String(), nil, tp.DialOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pconn.Close() })
	pc, pcconn, err := customersclient.Dial(cln.Addr().String(), nil, tp.DialOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pcconn.Close() })
	e.crash = &crashLedger{Ledger: pl}
	pst, err := store.New(e.pdb.App, store.WithCounterpartyKey(paymentstest.RefKey))
	if err != nil {
		t.Fatal(err)
	}
	e.store = pst
	log := logging.New(e.logs, "payments", slog.LevelDebug)
	// Generous timeouts: the three databases share a loaded test machine,
	// and a timed-out attempt would be a different test.
	// The fraud rules as deployed (fraud.DefaultConfig over payments' own
	// history), behind a switch a test can turn to other rules.
	e.fraud = &switchDecider{}
	e.fraud.def = e.fraudEngine(t, fraud.DefaultConfig())
	deps := Deps{Store: pst, Ledger: e.crash, Customers: pc, Identity: MetadataIdentity{CustomerTokens: testIDP.Verifier(testIssuer)}, Logger: log,
		Lease: testLease, CallTimeout: time.Minute, Fraud: e.fraud,
		StepUp: fraud.MockStepUp{Key: []byte("payments-test-step-up-key"), Code: testStepUpCode}}
	for _, o := range opts {
		o(e, &deps)
	}
	e.svc, err = New(deps)
	if err != nil {
		t.Fatal(err)
	}
	e.svc.crash = e.crashPoint
	psrv := NewGRPCServer(e.svc, ServerOptions{Policy: PaymentsPolicy(), Caller: MetadataService, Logger: log,
		Extra: tp.ServerOptions(otel.PublicEndpoint())})
	pln := listen(t)
	go func() { _ = psrv.Serve(pln) }()
	t.Cleanup(func() { psrv.Stop(ctx) })
	e.client = paymentsv1.NewPaymentServiceClient(dial(t, pln.Addr().String()))
	return e
}

// testIDP is the customer identity provider the integration env's
// customers and payments trust (MetadataIdentity with a verifier): every
// customer actor needs its token, as in production, so payments' calls to
// customers carry the token of the request they serve.
var testIDP = func() *usertokentest.Issuer {
	i, err := usertokentest.New()
	if err != nil {
		panic(err)
	}
	return i
}()

// callAs calls as svc for actor. A customer actor gets a token for its
// subject, as Kong forwards it.
func callAs(svc, actor, clientID string) context.Context {
	kv := []string{ServiceHeader, svc, ActorHeader, actor}
	if clientID != "" {
		kv = append(kv, ClientIDHeader, clientID)
	}
	if sub, ok := strings.CutPrefix(actor, "customer:"); ok {
		tok, err := testIDP.Mint(sub, testIssuer, 5*time.Minute)
		if err != nil {
			panic(err)
		}
		kv = append(kv, "authorization", "Bearer "+tok)
	}
	return metadata.AppendToOutgoingContext(context.Background(), kv...)
}

// subjects maps each test customer to the login subject they were created
// (and bound) under. Kong's actor is customer:<subject>, never the customer
// id: only the customers service maps one to the other (issue #123).
var subjects sync.Map // uuid.UUID -> string

// actorOf is the customer actor Kong would forward for the customer: their
// bound login subject. A customer the tests did not create gets a subject
// bound to nobody.
func actorOf(cid uuid.UUID) string {
	if sub, ok := subjects.Load(cid); ok {
		return "customer:" + sub.(string)
	}
	return "customer:unbound-" + cid.String()
}

// asCustomer calls as the api service on the customer's behalf.
func asCustomer(cid uuid.UUID) context.Context {
	return callAs(API, actorOf(cid), "mobile-app")
}

// customer creates a customer and, if verify, verifies their KYC (which
// opens their AED account) and funds it with fund fils.
func (e *env) customer(t *testing.T, verify bool, fund int64) (uuid.UUID, uuid.UUID) {
	t.Helper()
	return e.customerNamed(t, "", verify, fund)
}

// customerNamed is customer with a given legal name ("" for the default
// synthetic one).
func (e *env) customerNamed(t *testing.T, name string, verify bool, fund int64) (uuid.UUID, uuid.UUID) {
	t.Helper()
	n := e.n.Add(1)
	if name == "" {
		name = fmt.Sprintf("Mariam Testcustomer%d Al Hashimi", n)
	}
	// Created as the signed-in customer, through onboarding as Kong relays
	// it, so the login subject is bound for real.
	sub := fmt.Sprintf("login-%d", n)
	// KYC is submitted the same way: onboarding acts only for a customer
	// actor (#169 item 3).
	onb := callAs("onboarding", "customer:"+sub, "")
	r, err := e.customers.CreateCustomer(onb, &customersv1.CreateCustomerRequest{
		IdempotencyKey: fmt.Sprintf("create-%d", n), FullName: name,
		DateOfBirth: &date.Date{Year: 1990, Month: 4, Day: 17}, Nationality: "AE",
		Mobile: fmt.Sprintf("+9715%08d", n), Email: fmt.Sprintf("mariam%d@example.ae", n),
		EmiratesId: fmt.Sprintf("784-1990-%07d-1", n)})
	if err != nil {
		t.Fatal(err)
	}
	cid := uuid.MustParse(r.GetCustomer().GetId())
	subjects.Store(cid, sub)
	if !verify {
		return cid, uuid.New()
	}
	exp := time.Now().AddDate(3, 0, 0)
	k, err := e.customers.SubmitKyc(onb, &customersv1.SubmitKycRequest{IdempotencyKey: fmt.Sprintf("kyc-%d", n),
		CustomerId: cid.String(), Method: customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK,
		DocumentExpiresOn: &date.Date{Year: int32(exp.Year()), Month: int32(exp.Month()), Day: int32(exp.Day())}}) //nolint:gosec // calendar fields
	if err != nil || len(k.GetAccounts()) != 1 {
		t.Fatalf("kyc: %v %v", k, err)
	}
	acct := uuid.MustParse(k.GetAccounts()[0].GetLedgerAccountId())
	if fund > 0 {
		if _, err := e.ledger.Post(callAs("payments", "system:test", ""), &ledgerv1.PostRequest{
			IdempotencyKey: "fund-" + uuid.NewString(), Code: "payment_in",
			Entries: []*ledgerv1.Entry{
				{AccountId: e.settlement, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: fund, Currency: "AED"},
				{AccountId: acct.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: fund, Currency: "AED"},
			}}); err != nil {
			t.Fatalf("fund: %v", err)
		}
	}
	return cid, acct
}

func transferReq(key string, cid, from, to uuid.UUID, amount int64) *paymentsv1.CreateInternalTransferRequest {
	return &paymentsv1.CreateInternalTransferRequest{IdempotencyKey: key, CustomerId: cid.String(),
		DebtorAccountId: from.String(),
		Creditor:        &paymentsv1.CreateInternalTransferRequest_CreditorAccountId{CreditorAccountId: to.String()},
		AmountMinor:     amount, Currency: "AED"}
}

// postings counts the ledger transactions payments made for a payment.
func (e *env) postings(t *testing.T, paymentID string) int {
	t.Helper()
	var n int
	if err := e.ldb.Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM ledger.transactions WHERE idempotency_key = $1`, "pay:"+paymentID+":post").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// transfersFrom counts every transfer posting that debits acct, whatever
// its key.
func (e *env) transfersFrom(t *testing.T, acct uuid.UUID) int {
	t.Helper()
	var n int
	if err := e.ldb.Owner.QueryRow(context.Background(), `SELECT count(DISTINCT t.id) FROM ledger.transactions t
		JOIN ledger.entries en ON en.transaction_id = t.id WHERE t.code = 'transfer' AND en.account_id = $1 AND en.side = 'debit'`,
		acct).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) balance(t *testing.T, acct uuid.UUID) int64 {
	t.Helper()
	a, err := e.ledger.GetAccount(callAs("prove", "system:test", ""), &ledgerv1.GetAccountRequest{AccountId: acct.String()})
	if err != nil {
		t.Fatal(err)
	}
	return a.GetPostedBalanceMinor()
}

func (e *env) keyState(t *testing.T, key string) (string, int32) {
	t.Helper()
	var st string
	var code int32
	if err := e.pdb.Super.QueryRow(context.Background(), `SELECT state::text, coalesce(response_code, -1)
		FROM payments.idempotency_keys WHERE key = $1`, key).Scan(&st, &code); err != nil {
		t.Fatal(err)
	}
	return st, code
}

func (e *env) suspend(t *testing.T, cid uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	err := pgx.BeginFunc(ctx, e.cdb.Super, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('mizan.service', 'customers', true), set_config('mizan.actor', 'system:test', true)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE customers.customers SET status = 'suspended' WHERE id = $1`, cid)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// lapseKyc moves the expiry of the customer's verified KYC record into the
// past, as time passing would, without running the expiry job: the record
// stays verified and the customer active. Test setup only: the superuser
// with the triggers off.
func (e *env) lapseKyc(t *testing.T, cid uuid.UUID) {
	t.Helper()
	if _, err := e.cdb.Super.Exec(context.Background(), `BEGIN; SET LOCAL session_replication_role = replica;
		UPDATE customers.kyc_records SET expires_at = now() - interval '1 minute' WHERE customer_id = '`+cid.String()+`' AND state = 'verified';
		COMMIT`); err != nil {
		t.Fatal(err)
	}
}

func paymentID(err error) string { return paymentserr.Info(err).GetMetadata()["payment_id"] }

// switchedCustomers counts actor resolutions and can make them fail as if
// the customers service were down.
type switchedCustomers struct {
	Customers
	down     atomic.Bool
	resolves atomic.Int64
}

func (c *switchedCustomers) ResolveActor(ctx context.Context, actor string) (uuid.UUID, error) {
	c.resolves.Add(1)
	if c.down.Load() {
		return uuid.Nil, status.Error(codes.Unavailable, "customers is down")
	}
	return c.Customers.ResolveActor(ctx, actor)
}

func TestInternalTransfers(t *testing.T) {
	sw := &switchedCustomers{}
	e := newEnv(t, func(_ *env, d *Deps) { sw.Customers = d.Customers; d.Customers = sw })
	ctx := context.Background()
	const reference = "December rent flat 12"
	alice, aliceAcct := e.customer(t, true, 100_000_00)
	bob, bobAcct := e.customer(t, true, 0)
	carol, _ := e.customer(t, true, 0)

	var first *paymentsv1.CreateInternalTransferResponse
	t.Run("happy path: settled, one posting, both sides can read it", func(t *testing.T) {
		req := transferReq("rent-dec", alice, aliceAcct, bobAcct, 2500_00)
		req.Reference = reference
		r, err := e.client.CreateInternalTransfer(asCustomer(alice), req)
		if err != nil {
			t.Fatal(err)
		}
		p := r.GetPayment()
		if r.GetReplayed() || p.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED ||
			p.GetKind() != paymentsv1.PaymentKind_PAYMENT_KIND_INTERNAL || p.GetLedgerTransactionId() == "" ||
			p.GetReference() != reference || p.GetAmountMinor() != 2500_00 {
			t.Fatalf("%v", r)
		}
		first = r
		if e.postings(t, p.GetId()) != 1 || e.balance(t, aliceAcct) != 97_500_00 || e.balance(t, bobAcct) != 2500_00 {
			t.Fatal("want one posting and the money moved")
		}
		for _, who := range []uuid.UUID{alice, bob} {
			g, err := e.client.GetPayment(asCustomer(who), &paymentsv1.GetPaymentRequest{PaymentId: p.GetId()})
			if err != nil || g.GetPayment().GetLedgerTransactionId() != p.GetLedgerTransactionId() {
				t.Fatalf("get as %s: %v %v", who, g, err)
			}
			l, err := e.client.ListPayments(asCustomer(who), &paymentsv1.ListPaymentsRequest{CustomerId: who.String()})
			if err != nil || len(l.GetPayments()) != 1 || l.GetPayments()[0].GetId() != p.GetId() {
				t.Fatalf("list as %s: %v %v", who, l, err)
			}
		}
		_, err = e.client.GetPayment(asCustomer(carol), &paymentsv1.GetPaymentRequest{PaymentId: p.GetId()})
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYMENT_NOT_FOUND)
		if _, err := e.client.GetPayment(callAs(Console, "user:staff1", ""), &paymentsv1.GetPaymentRequest{PaymentId: p.GetId()}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the recipient sees no sender ids; the sender and staff see everything (#169)", func(t *testing.T) {
		p := first.GetPayment()
		full := func(t *testing.T, who string, q *paymentsv1.Payment) {
			t.Helper()
			if q.GetCustomerId() != alice.String() || q.GetDebtorAccountId() != aliceAcct.String() ||
				q.GetCreditorAccountId() != bobAcct.String() || q.GetReference() != reference {
				t.Fatalf("%s: want the full payment, got %v", who, q)
			}
		}
		redacted := func(t *testing.T, q *paymentsv1.Payment) {
			t.Helper()
			if q.GetCustomerId() != "" || q.GetDebtorAccountId() != "" || q.GetPayeeId() != "" ||
				q.GetLedgerHoldId() != "" || q.GetLedgerVoidId() != "" || q.GetRejectReason() != "" {
				t.Fatalf("recipient sees sender fields: %v", q)
			}
			if q.GetId() != p.GetId() || q.GetAmountMinor() != 2500_00 || q.GetCurrency() != p.GetCurrency() ||
				q.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED || q.GetCreditorAccountId() != bobAcct.String() ||
				q.GetReference() != reference || q.GetLedgerTransactionId() != p.GetLedgerTransactionId() || q.GetCreatedAt() == nil {
				t.Fatalf("recipient lost its own fields: %v", q)
			}
		}
		g, err := e.client.GetPayment(asCustomer(bob), &paymentsv1.GetPaymentRequest{PaymentId: p.GetId()})
		if err != nil {
			t.Fatal(err)
		}
		redacted(t, g.GetPayment())
		l, err := e.client.ListPayments(asCustomer(bob), &paymentsv1.ListPaymentsRequest{CustomerId: bob.String()})
		if err != nil || len(l.GetPayments()) != 1 {
			t.Fatalf("%v %v", l, err)
		}
		redacted(t, l.GetPayments()[0])

		g, err = e.client.GetPayment(asCustomer(alice), &paymentsv1.GetPaymentRequest{PaymentId: p.GetId()})
		if err != nil {
			t.Fatal(err)
		}
		full(t, "sender get", g.GetPayment())
		l, err = e.client.ListPayments(asCustomer(alice), &paymentsv1.ListPaymentsRequest{CustomerId: alice.String()})
		if err != nil || len(l.GetPayments()) != 1 {
			t.Fatalf("%v %v", l, err)
		}
		full(t, "sender list", l.GetPayments()[0])

		staff := callAs(Console, "user:staff1", "")
		g, err = e.client.GetPayment(staff, &paymentsv1.GetPaymentRequest{PaymentId: p.GetId()})
		if err != nil {
			t.Fatal(err)
		}
		full(t, "staff get", g.GetPayment())
		l, err = e.client.ListPayments(staff, &paymentsv1.ListPaymentsRequest{CustomerId: bob.String()})
		if err != nil || len(l.GetPayments()) != 1 {
			t.Fatalf("%v %v", l, err)
		}
		full(t, "staff list of the recipient", l.GetPayments()[0])
	})

	t.Run("replay returns the same payment and posts nothing", func(t *testing.T) {
		req := transferReq("rent-dec", alice, aliceAcct, bobAcct, 2500_00)
		req.Reference = reference
		r, err := e.client.CreateInternalTransfer(asCustomer(alice), req)
		if err != nil || !r.GetReplayed() || r.GetPayment().GetId() != first.GetPayment().GetId() ||
			r.GetPayment().GetLedgerTransactionId() != first.GetPayment().GetLedgerTransactionId() {
			t.Fatalf("%v %v", r, err)
		}
		if e.postings(t, first.GetPayment().GetId()) != 1 || e.balance(t, aliceAcct) != 97_500_00 {
			t.Fatal("the replay moved money")
		}
		// Keys are per API client: the same key from another app is a new transfer.
		other := callAs(API, actorOf(alice), "web-app")
		r2, err := e.client.CreateInternalTransfer(other, transferReq("rent-dec", alice, aliceAcct, bobAcct, 1))
		if err != nil || r2.GetReplayed() || r2.GetPayment().GetId() == first.GetPayment().GetId() {
			t.Fatalf("other client: %v %v", r2, err)
		}
	})

	t.Run("same key, different request: refused", func(t *testing.T) {
		_, err := e.client.CreateInternalTransfer(asCustomer(alice), transferReq("rent-dec", alice, aliceAcct, bobAcct, 2600_00))
		wantReason(t, err, codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED)
	})

	t.Run("8 concurrent identical requests: one ledger transaction", func(t *testing.T) {
		const n = 8
		req := transferReq("concurrent-1", alice, aliceAcct, bobAcct, 10_00)
		var wg sync.WaitGroup
		resps := make([]*paymentsv1.CreateInternalTransferResponse, n)
		errs := make([]error, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				resps[i], errs[i] = e.client.CreateInternalTransfer(asCustomer(alice), req)
			}(i)
		}
		close(start)
		wg.Wait()
		var ok int
		var pid string
		for i := 0; i < n; i++ {
			switch {
			case errs[i] == nil:
				ok++
				if pid != "" && resps[i].GetPayment().GetId() != pid {
					t.Fatalf("two payments: %s %s", pid, resps[i].GetPayment().GetId())
				}
				pid = resps[i].GetPayment().GetId()
			case paymentserr.Reason(errs[i]) == paymentserr.ReasonName(paymentsv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_IN_PROGRESS):
			default:
				t.Fatalf("request %d: %v", i, errs[i])
			}
		}
		if ok == 0 {
			t.Fatal("no request succeeded")
		}
		// The ones told to come back get the same answer.
		r, err := e.client.CreateInternalTransfer(asCustomer(alice), req)
		if err != nil || r.GetPayment().GetId() != pid || !r.GetReplayed() {
			t.Fatalf("retry: %v %v", r, err)
		}
		if e.postings(t, pid) != 1 {
			t.Fatalf("postings %d", e.postings(t, pid))
		}
	})

	t.Run("KYC not verified, or suspended: refused, nothing posted, refusal replayed", func(t *testing.T) {
		dave, daveAcct := e.customer(t, false, 0)
		_, err := e.client.CreateInternalTransfer(asCustomer(dave), transferReq("dave-1", dave, daveAcct, bobAcct, 100))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_KYC_NOT_VERIFIED)
		pid := paymentID(err)
		g, gerr := e.client.GetPayment(asCustomer(dave), &paymentsv1.GetPaymentRequest{PaymentId: pid})
		if gerr != nil || g.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_REJECTED ||
			g.GetPayment().GetRejectReason() != "kyc_not_verified" || e.postings(t, pid) != 0 {
			t.Fatalf("%v %v", g, gerr)
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(dave), transferReq("dave-1", dave, daveAcct, bobAcct, 100))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_KYC_NOT_VERIFIED)
		if paymentID(err) != pid {
			t.Fatal("the replayed refusal names another payment")
		}

		erin, erinAcct := e.customer(t, true, 1000_00)
		e.suspend(t, erin)
		_, err = e.client.CreateInternalTransfer(asCustomer(erin), transferReq("erin-1", erin, erinAcct, bobAcct, 100))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_SUSPENDED)
		if e.postings(t, paymentID(err)) != 0 || e.balance(t, erinAcct) != 1000_00 {
			t.Fatal("a suspended customer's money moved")
		}
	})

	t.Run("KYC past its expiry before the expiry job runs: refused, nothing posted", func(t *testing.T) {
		// The record is still verified and the customer active: only its
		// expires_at has passed. The expiry job (MAINTENANCE_INTERVAL) has not
		// run yet, so nothing but the date says the KYC lapsed.
		fay, fayAcct := e.customer(t, true, 1000_00)
		e.lapseKyc(t, fay)
		_, err := e.client.CreateInternalTransfer(asCustomer(fay), transferReq("fay-1", fay, fayAcct, bobAcct, 100))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_KYC_NOT_VERIFIED)
		if e.postings(t, paymentID(err)) != 0 || e.balance(t, fayAcct) != 1000_00 {
			t.Fatal("money moved on a KYC past its expiry")
		}
	})

	t.Run("accounts: the debtor's own, the creditor a customer account", func(t *testing.T) {
		_, err := e.client.CreateInternalTransfer(asCustomer(alice), transferReq("acct-1", alice, bobAcct, aliceAcct, 100))
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND)
		if paymentserr.Info(err).GetMetadata()["account"] != "debtor" {
			t.Fatalf("%v", err)
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(alice), transferReq("acct-2", alice, aliceAcct, uuid.MustParse(e.settlement), 100))
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND)
		_, err = e.client.CreateInternalTransfer(asCustomer(alice), transferReq("acct-3", alice, aliceAcct, uuid.New(), 100))
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND)
		if paymentserr.Info(err).GetMetadata()["account"] != "creditor" {
			t.Fatalf("%v", err)
		}
	})

	t.Run("single and daily limits: refused, nothing posted", func(t *testing.T) {
		// Standard tier: 50,000.00 single, 100,000.00 a day.
		frank, frankAcct := e.customer(t, true, 200_000_00)
		_, err := e.client.CreateInternalTransfer(asCustomer(frank), transferReq("frank-0", frank, frankAcct, bobAcct, 50_000_01))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_LIMIT_EXCEEDED)
		if paymentserr.Info(err).GetMetadata()["limit"] != "single_payment" || e.postings(t, paymentID(err)) != 0 {
			t.Fatalf("%v", err)
		}
		for i := 1; i <= 2; i++ {
			if _, err := e.client.CreateInternalTransfer(asCustomer(frank),
				transferReq(fmt.Sprintf("frank-%d", i), frank, frankAcct, bobAcct, 50_000_00)); err != nil {
				t.Fatal(err)
			}
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(frank), transferReq("frank-3", frank, frankAcct, bobAcct, 1))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_LIMIT_EXCEEDED)
		if paymentserr.Info(err).GetMetadata()["limit"] != "daily_outflow" || e.postings(t, paymentID(err)) != 0 ||
			e.balance(t, frankAcct) != 100_000_00 {
			t.Fatalf("%v", err)
		}
	})

	t.Run("insufficient funds: mapped from the ledger, payment rejected, key failed", func(t *testing.T) {
		gina, ginaAcct := e.customer(t, true, 10_00)
		_, err := e.client.CreateInternalTransfer(asCustomer(gina), transferReq("gina-1", gina, ginaAcct, bobAcct, 20_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS)
		pid := paymentID(err)
		g, gerr := e.client.GetPayment(asCustomer(gina), &paymentsv1.GetPaymentRequest{PaymentId: pid})
		if gerr != nil || g.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_REJECTED ||
			g.GetPayment().GetRejectReason() != "insufficient_funds" {
			t.Fatalf("%v %v", g, gerr)
		}
		// The recipient does not learn why the sender's payment failed (#169).
		g, gerr = e.client.GetPayment(asCustomer(bob), &paymentsv1.GetPaymentRequest{PaymentId: pid})
		if gerr != nil || g.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_REJECTED ||
			g.GetPayment().GetRejectReason() != "" || g.GetPayment().GetCustomerId() != "" {
			t.Fatalf("recipient: %v %v", g, gerr)
		}
		if st, code := e.keyState(t, "gina-1"); st != "failed" || code != int32(codes.FailedPrecondition) {
			t.Fatalf("key %s %d", st, code)
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(gina), transferReq("gina-1", gina, ginaAcct, bobAcct, 20_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS)
		// A rejected payment does not count towards the limits.
		if _, err := e.client.CreateInternalTransfer(asCustomer(gina), transferReq("gina-2", gina, ginaAcct, bobAcct, 10_00)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("crash after the ledger posted: the retry finishes with one posting", func(t *testing.T) {
		hana, hanaAcct := e.customer(t, true, 1000_00)
		req := transferReq("hana-1", hana, hanaAcct, bobAcct, 300_00)
		e.crash.crashes.Store(1)
		_, err := e.client.CreateInternalTransfer(asCustomer(hana), req)
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		if e.transfersFrom(t, hanaAcct) != 1 {
			t.Fatal("the ledger did not post before the crash")
		}
		if st, _ := e.keyState(t, "hana-1"); st != "in_progress" {
			t.Fatalf("key %s", st)
		}
		// Within the lease the attempt still holds the key.
		_, err = e.client.CreateInternalTransfer(asCustomer(hana), req)
		wantReason(t, err, codes.Aborted, paymentsv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_IN_PROGRESS)
		// After it, the retry takes over: no new decision, the same ledger key.
		e.svc.lease.Store(int64(-time.Hour))
		defer e.svc.lease.Store(int64(testLease))
		r, err := e.client.CreateInternalTransfer(asCustomer(hana), req)
		if err != nil || r.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED {
			t.Fatalf("%v %v", r, err)
		}
		if e.postings(t, r.GetPayment().GetId()) != 1 || e.transfersFrom(t, hanaAcct) != 1 || e.balance(t, hanaAcct) != 700_00 {
			t.Fatal("want exactly one posting")
		}

		// The same crash, finished by recovery instead of a retry.
		e.crash.crashes.Store(1)
		req2 := transferReq("hana-2", hana, hanaAcct, bobAcct, 100_00)
		_, err = e.client.CreateInternalTransfer(asCustomer(hana), req2)
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		n, err := e.svc.RecoverStale(ctx)
		if err != nil || n < 1 {
			t.Fatalf("recovered %d %v", n, err)
		}
		r2, err := e.client.CreateInternalTransfer(asCustomer(hana), req2)
		if err != nil || !r2.GetReplayed() || r2.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED {
			t.Fatalf("%v %v", r2, err)
		}
		if e.transfersFrom(t, hanaAcct) != 2 || e.balance(t, hanaAcct) != 600_00 {
			t.Fatal("want exactly two postings in all")
		}
	})

	t.Run("authorisation refusals", func(t *testing.T) {
		req := transferReq("authz-1", alice, aliceAcct, bobAcct, 1)
		for _, c := range []struct {
			ctx    context.Context
			code   codes.Code
			reason paymentsv1.ErrorReason
		}{
			{callAs(Console, "user:staff1", ""), codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED},
			{callAs("customers", "system:x", ""), codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED},
			{callAs("payments", "system:x", ""), codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED},
			{asCustomer(bob), codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH},
			// The customer plane carries customer actors only: refused before actFor.
			{callAs(API, "user:staff1", "mobile-app"), codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING},
			{callAs(API, actorOf(alice), ""), codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING},
		} {
			_, err := e.client.CreateInternalTransfer(c.ctx, req)
			wantReason(t, err, c.code, c.reason)
		}
		_, err := e.client.ListPayments(asCustomer(bob), &paymentsv1.ListPaymentsRequest{CustomerId: alice.String()})
		wantReason(t, err, codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH)
		var keys int
		if err := e.pdb.Super.QueryRow(ctx, `SELECT count(*) FROM payments.idempotency_keys WHERE key = 'authz-1'`).Scan(&keys); err != nil || keys != 0 {
			t.Fatalf("a refused call claimed a key: %d %v", keys, err)
		}
	})

	t.Run("customer actors are resolved through customers, never read as an id (#123)", func(t *testing.T) {
		keyClaimed := func(key string) bool {
			var n int
			if err := e.pdb.Super.QueryRow(ctx, `SELECT count(*) FROM payments.idempotency_keys WHERE key = $1`, key).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n != 0
		}
		before := e.balance(t, aliceAcct)

		// Alice's customer id as the actor is not her login: it is bound to
		// nobody, so payments finds no customer and records nothing.
		_, err := e.client.CreateInternalTransfer(callAs(API, "customer:"+alice.String(), "mobile-app"),
			transferReq("idact-1", alice, aliceAcct, bobAcct, 1_00))
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND)
		// A signed-in person who has not onboarded: every RPC is NOT_FOUND.
		nobody := callAs(API, "customer:login-nobody", "mobile-app")
		_, err = e.client.CreateInternalTransfer(nobody, transferReq("idact-2", alice, aliceAcct, bobAcct, 1_00))
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND)
		_, err = e.client.GetPayment(nobody, &paymentsv1.GetPaymentRequest{PaymentId: first.GetPayment().GetId()})
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND)
		_, err = e.client.ListPayments(nobody, &paymentsv1.ListPaymentsRequest{CustomerId: alice.String()})
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND)

		// Carol cannot pay from Alice's account, naming Alice or herself, nor
		// read Alice's payments.
		_, err = e.client.CreateInternalTransfer(asCustomer(carol), transferReq("idact-3", alice, aliceAcct, bobAcct, 1_00))
		wantReason(t, err, codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH)
		_, err = e.client.CreateInternalTransfer(asCustomer(carol), transferReq("idact-4", carol, aliceAcct, bobAcct, 1_00))
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND)
		_, err = e.client.GetPayment(asCustomer(carol), &paymentsv1.GetPaymentRequest{PaymentId: first.GetPayment().GetId()})
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYMENT_NOT_FOUND)
		_, err = e.client.ListPayments(asCustomer(carol), &paymentsv1.ListPaymentsRequest{CustomerId: alice.String()})
		wantReason(t, err, codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH)

		// Staff are not resolved; a customer is, once per request.
		n := sw.resolves.Load()
		if _, err := e.client.GetPayment(callAs(Console, "user:staff1", ""), &paymentsv1.GetPaymentRequest{PaymentId: first.GetPayment().GetId()}); err != nil {
			t.Fatal(err)
		}
		if sw.resolves.Load() != n {
			t.Fatal("a staff actor was resolved")
		}
		if _, err := e.client.GetPayment(asCustomer(alice), &paymentsv1.GetPaymentRequest{PaymentId: first.GetPayment().GetId()}); err != nil {
			t.Fatal(err)
		}
		if got := sw.resolves.Load() - n; got != 1 {
			t.Fatalf("%d resolutions for one request", got)
		}

		// customers down: UNAVAILABLE, nothing claimed or posted; the same
		// request succeeds once it is back.
		sw.down.Store(true)
		req := transferReq("idact-5", alice, aliceAcct, bobAcct, 1_00)
		_, err = e.client.CreateInternalTransfer(asCustomer(alice), req)
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		_, err = e.client.GetPayment(asCustomer(alice), &paymentsv1.GetPaymentRequest{PaymentId: first.GetPayment().GetId()})
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		sw.down.Store(false)

		for _, k := range []string{"idact-1", "idact-2", "idact-3", "idact-5"} {
			if keyClaimed(k) {
				t.Fatalf("refused request %s claimed its key", k)
			}
		}
		if e.balance(t, aliceAcct) != before {
			t.Fatal("a refused request moved money")
		}
		r, err := e.client.CreateInternalTransfer(asCustomer(alice), req)
		if err != nil || r.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED {
			t.Fatalf("retry after the outage: %v %v", r, err)
		}
	})

	t.Run("list pages, newest first", func(t *testing.T) {
		var all []string
		tok := ""
		for {
			l, err := e.client.ListPayments(callAs(Console, "user:staff1", ""),
				&paymentsv1.ListPaymentsRequest{CustomerId: alice.String(), PageSize: 2, PageToken: tok})
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range l.GetPayments() {
				all = append(all, p.GetId())
			}
			if tok = l.GetNextPageToken(); tok == "" {
				break
			}
		}
		var want []string
		if err := pgx.BeginFunc(ctx, e.pdb.Super, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT id::text FROM payments.payments WHERE customer_id = $1 ORDER BY created_at DESC, id DESC`, alice)
			if err != nil {
				return err
			}
			want, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if strings.Join(all, ",") != strings.Join(want, ",") || len(all) < 5 {
			t.Fatalf("pages %v, want %v", all, want)
		}
	})

	t.Run("no personal data in the logs", func(t *testing.T) {
		logs := e.logs.String()
		if !strings.Contains(logs, "transfer settled") {
			t.Fatal("logs not captured")
		}
		rows, err := e.cdb.Super.Query(ctx, `SELECT iban FROM customers.customer_accounts`)
		if err != nil {
			t.Fatal(err)
		}
		ibans, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ibans) == 0 {
			t.Fatalf("ibans %v %v", ibans, err)
		}
		for _, secret := range append(ibans, reference, "Mariam", "Testcustomer", "@example.ae", "+9715", "784-1990") {
			if strings.Contains(logs, secret) {
				t.Fatalf("logs contain %q", secret)
			}
		}
	})
}

// TestCustomerTokenEndToEnd: a customer's request reaches payments with
// the customer's token, and payments forwards that token to customers with
// the customer actor, which customers requires; no service gets a customer
// actor past customers on its word.
func TestCustomerTokenEndToEnd(t *testing.T) {
	e := newEnv(t)
	cid, _ := e.customer(t, true, 0)
	// ListPayments resolves the actor through customers: only possible if
	// payments forwarded the token.
	if _, err := e.client.ListPayments(asCustomer(cid), &paymentsv1.ListPaymentsRequest{CustomerId: cid.String()}); err != nil {
		t.Fatalf("customer's request through payments: %v", err)
	}
	// The customer's request without a token is refused by payments.
	bare := metadata.AppendToOutgoingContext(context.Background(), ServiceHeader, API, ActorHeader, actorOf(cid), ClientIDHeader, "mobile-app")
	_, err := e.client.ListPayments(bare, &paymentsv1.ListPaymentsRequest{CustomerId: cid.String()})
	wantReason(t, err, codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)
	// payments (or prove) asserting the customer actor to customers without
	// the token is refused; with it, accepted.
	for _, svc := range []string{"payments", "prove"} {
		bare := metadata.AppendToOutgoingContext(context.Background(), ServiceHeader, svc, ActorHeader, actorOf(cid))
		if _, err := e.customers.ResolveCustomerActor(bare, &customersv1.ResolveCustomerActorRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("%s without the token: %v, want UNAUTHENTICATED", svc, err)
		}
		r, err := e.customers.ResolveCustomerActor(callAs(svc, actorOf(cid), ""), &customersv1.ResolveCustomerActorRequest{})
		if err != nil || r.GetCustomerId() != cid.String() {
			t.Fatalf("%s with the token: %v %v", svc, r, err)
		}
	}
}
