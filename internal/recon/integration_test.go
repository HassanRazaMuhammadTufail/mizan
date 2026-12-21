package recon_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	ledgerstore "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	paymentssvc "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	paymentsstore "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

const (
	pgImage  = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"
	password = "test-only-password"
	bicMizan = "MIZNAEA0XXX"
	bicOther = "FKRLAEA0XXX"
	// Names in the pacs.008s: they must never reach a report or a log.
	nameMizanCustomer = "Layla Example"
	nameOther         = "Omar Sample"
)

func repoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate source file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// dbs is one Postgres with the payments and recon databases, bootstrapped
// and migrated as every environment does it.
type dbs struct {
	paySuper    *pgxpool.Pool // fixtures
	payApp      *pgxpool.Pool // the payments service's own login; recon has none
	reconApp    *pgxpool.Pool
	reconAudit  *pgxpool.Pool
	reconOwner  *pgxpool.Pool
	reconMigrat *goose.Provider
}

func newDBs(t *testing.T) dbs {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	initDir := filepath.Join(repoRoot(t), "deploy", "postgres", "init")
	ctr, err := tcpostgres.Run(ctx, pgImage,
		tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("test"),
		tcpostgres.WithOrderedInitScripts(filepath.Join(initDir, "01-databases.sql"),
			filepath.Join(initDir, "04-payments-roles.sql"), filepath.Join(initDir, "10-recon-roles.sql")),
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithDeadline(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	hp, err := ctr.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	dsn := func(user, pw, dbname string) string {
		return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", user, pw, hp, dbname)
	}
	open := func(user, pw, dbname string) *pgxpool.Pool {
		var p *pgxpool.Pool
		var err error
		for attempt := 0; attempt < 20; attempt++ {
			p, err = db.Open(ctx, db.Config{DSN: dsn(user, pw, dbname), AllowInsecureForTests: true, MaxConns: 4})
			if err == nil || !strings.Contains(err.Error(), "57P03") {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("connect as %s: %v", user, err)
		}
		t.Cleanup(p.Close)
		return p
	}
	var out dbs
	out.paySuper = open("postgres", "test", "payments")
	for _, q := range []string{
		fmt.Sprintf("ALTER ROLE mizan_payments_migrate PASSWORD '%s'", password),
		fmt.Sprintf("CREATE ROLE payments_svc LOGIN PASSWORD '%s' IN ROLE mizan_payments_app", password),
		fmt.Sprintf("ALTER ROLE mizan_recon_migrate PASSWORD '%s'", password),
		fmt.Sprintf("CREATE ROLE recon_svc LOGIN PASSWORD '%s' IN ROLE mizan_recon_app", password),
		fmt.Sprintf("CREATE ROLE recon_audit LOGIN PASSWORD '%s' IN ROLE mizan_recon_auditor", password),
	} {
		if _, err := out.paySuper.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	migrate := func(user, dbname, dir string) *goose.Provider {
		mdb, err := sql.Open("pgx", dsn(user, password, dbname))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mdb.Close() })
		prov, err := goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join(repoRoot(t), "migrations", dir)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := prov.Up(ctx); err != nil {
			t.Fatalf("migrate %s: %v", dir, err)
		}
		return prov
	}
	migrate("mizan_payments_migrate", "payments", "payments")
	out.reconMigrat = migrate("mizan_recon_migrate", "recon", "recon")
	out.payApp = open("payments_svc", password, "payments")
	out.reconApp = open("recon_svc", password, "recon")
	out.reconAudit = open("recon_audit", password, "recon")
	out.reconOwner = open("mizan_recon_migrate", password, "recon")
	return out
}

// syncBuffer collects logs from several goroutines.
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

type env struct {
	t        *testing.T
	ctx      context.Context
	d        dbs
	ldb      ledgertest.DB
	payments ledgerv1.LedgerServiceClient // the ledger as the payments service
	rail     *rail.Rail
	railURL  string
	mizan    *http.Client // Mizan's participant certificate
	reader   *http.Client // the read-only "recon" statement certificate
	other    *http.Client
	settle   string // ledger settlement account
	customer string // ledger customer account
	custID   string
	orig     string // Mizan's originator IBAN at the rail
	custIBAN string // a Mizan customer's IBAN
	otherAcc string // an account at the other bank
	logs     *syncBuffer
	rec      *recon.Reconciler
	store    recon.PGStore
	prove    ledgerv1.LedgerServiceClient
	ledgerAs func(name string) ledgerv1.LedgerServiceClient
	// paymentsAs is a payments API client with the named certificate.
	paymentsAs func(name string) paymentsv1.PaymentServiceClient
}

// noLedger and noCustomers satisfy the payments service's constructor;
// the reconciliation read calls neither.
type (
	noLedger    struct{ paymentssvc.Ledger }
	noCustomers struct{ paymentssvc.Customers }
)

func ibanOf(t *testing.T, bank, n string) string {
	t.Helper()
	i, err := iban.New("AE", bank, "00000000000000"+n)
	if err != nil {
		t.Fatal(err)
	}
	return i.Electronic()
}

// newEnv starts the ledger, the rail and the databases. extra are ledger
// methods recon may call beyond the three reads (the suspense tests add Post
// and Reverse).
func newEnv(t *testing.T, d0 time.Time, extra ...string) *env {
	t.Helper()
	ctx := context.Background()
	e := &env{t: t, ctx: ctx, d: newDBs(t), ldb: ledgertest.New(t), logs: &syncBuffer{}}
	quiet := slog.New(slog.DiscardHandler)
	ca := mtlstest.NewCA(t, "recon test CA")

	// The ledger as it runs: mTLS, certificate identity, and its policy with
	// exactly the rows docs/design/reconciliation.md asks for: "recon" may
	// call GetBusinessDay, GetAccount and ListEntries.
	pol := ledgersvc.LedgerPolicy()
	for _, m := range []string{ledgerv1.LedgerService_GetBusinessDay_FullMethodName,
		ledgerv1.LedgerService_GetAccount_FullMethodName, ledgerv1.LedgerService_ListEntries_FullMethodName} {
		pol[m] = append(append([]string{}, pol[m]...), recon.Service)
	}
	for _, m := range extra {
		pol[m] = append(append([]string{}, pol[m]...), recon.Service)
	}
	scfg, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	lsrv := ledgersvc.NewGRPCServer(ledgersvc.New(ledgerstore.New(e.ldb.App), ledgersvc.CertIdentity{}, quiet),
		ledgersvc.ServerOptions{Credentials: credentials.NewTLS(scfg), Policy: pol, Caller: ledgersvc.CertService, Logger: quiet})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = lsrv.Serve(ln) }()
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		lsrv.Stop(c)
	})
	ledgerAs := func(name string) ledgerv1.LedgerServiceClient {
		cfg, err := mtls.ClientConfig(ca.Issue(name), "ledger")
		if err != nil {
			t.Fatal(err)
		}
		conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return ledgerv1.NewLedgerServiceClient(conn)
	}
	prove := ledgerAs("prove")
	e.prove, e.ledgerAs = prove, ledgerAs
	e.payments = ledgerAs("payments")
	a, err := prove.OpenAccount(e.as(), &ledgerv1.OpenAccountRequest{Code: "settlement:recon-aani:AED",
		Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET, AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"})
	if err != nil {
		t.Fatal(err)
	}
	e.settle = a.GetId()
	e.custID = uuid.NewString()
	a, err = prove.OpenAccount(e.as(), &ledgerv1.OpenAccountRequest{Code: "cust:" + e.custID + ":AED",
		Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER,
		Currency: "AED", CustomerId: e.custID, ProductCode: "current"})
	if err != nil {
		t.Fatal(err)
	}
	e.customer = a.GetId()
	if _, err := e.ldb.Owner.Exec(ctx, `UPDATE ledger.business_days SET business_date = $1 WHERE status = 'open'`, d0); err != nil {
		t.Fatal(err)
	}

	// The payments service as it runs: mTLS, certificate identity and its
	// production policy, in which only "recon" may call
	// ListPaymentsForReconciliation. Reconciliation reads payments through
	// it with the "recon" certificate; it has no payments database login.
	pcfg, err := mtls.ServerConfig(ca.Issue("payments"))
	if err != nil {
		t.Fatal(err)
	}
	pst, err := paymentsstore.New(e.d.payApp)
	if err != nil {
		t.Fatal(err)
	}
	psvc, err := paymentssvc.New(paymentssvc.Deps{Store: pst, Ledger: noLedger{}, Customers: noCustomers{},
		Identity: paymentssvc.CertIdentity{}, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	psrv := paymentssvc.NewGRPCServer(psvc, paymentssvc.ServerOptions{Credentials: credentials.NewTLS(pcfg),
		Policy: paymentssvc.PaymentsPolicy(), Caller: paymentssvc.CertService, Logger: quiet})
	pln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = psrv.Serve(pln) }()
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		psrv.Stop(c)
	})
	paymentsAs := func(name string) paymentsv1.PaymentServiceClient {
		cfg, err := mtls.ClientConfig(ca.Issue(name), "payments")
		if err != nil {
			t.Fatal(err)
		}
		conn, err := grpc.NewClient(pln.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return paymentsv1.NewPaymentServiceClient(conn)
	}
	e.paymentsAs = paymentsAs

	// The rail, over mTLS, with Mizan ("payments") and another bank. No
	// callbacks: these tests drive the payments side themselves.
	railFiles := ca.Issue("simulators")
	r, err := rail.New(rail.Config{Seed: 1, TLS: railFiles, BusinessDate: d0, Logger: quiet,
		Participants: []rail.Participant{{BIC: bicMizan, Name: "payments", StatementReaders: []string{"recon"}}, {BIC: bicOther, Name: "otherbank"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	e.rail = r
	rcfg, err := mtls.ServerConfig(railFiles)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(r.Handler())
	srv.TLS = rcfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	e.railURL = srv.URL
	client := func(name string) *http.Client {
		tc, err := mtls.ClientConfig(ca.Issue(name), "simulators")
		if err != nil {
			t.Fatal(err)
		}
		return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}
	}
	e.mizan, e.other, e.reader = client("payments"), client("otherbank"), client("recon")
	e.orig, e.custIBAN, e.otherAcc = ibanOf(t, "999", "01"), ibanOf(t, "999", "02"), ibanOf(t, "888", "03")

	e.store = recon.PGStore{Pool: e.d.reconApp}
	e.rec = &recon.Reconciler{
		Rail:                recon.RailStatements{BaseURL: e.railURL, Client: e.mizan, Accounts: []string{e.orig, e.custIBAN}},
		Ledger:              recon.GRPCLedger{Client: ledgerAs(recon.Service), SettlementAccountID: e.settle},
		Payments:            recon.GRPCPayments{Client: paymentsAs(recon.Service)},
		Store:               e.store,
		SettlementAccountID: e.settle,
		Logger:              slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Poll:                time.Second,
	}
	return e
}

func (e *env) as() context.Context {
	return metadata.AppendToOutgoingContext(e.ctx, ledgersvc.ActorHeader, "system:recon-test")
}

// ---- rail --------------------------------------------------------------

func (e *env) do(c *http.Client, path string, body []byte) int {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(e.ctx, http.MethodPost, e.railURL+path, bytes.NewReader(body))
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

type transfer struct {
	uetr, e2e string
	minor     int64
}

// railSend settles a credit transfer at the rail and waits for it.
func (e *env) railSend(outbound bool, minor int64) transfer {
	e.t.Helper()
	return e.railSendTo(outbound, minor, e.custIBAN)
}

// railSendTo is railSend with the Mizan IBAN an inbound payment is for.
func (e *env) railSendTo(outbound bool, minor int64, custIBAN string) transfer {
	e.t.Helper()
	u, err := iso20022.NewUETR()
	if err != nil {
		e.t.Fatal(err)
	}
	ct := iso20022.CreditTransfer{MessageID: "MSG" + u[:8], CreatedAt: time.Now().UTC().Truncate(time.Second),
		SettlementMethod: iso20022.SettleCLRG, EndToEndID: "E2E" + u[:8], UETR: u,
		Amount: iso20022.Amount{Minor: minor, Currency: "AED"}}
	c := e.mizan
	if outbound {
		ct.Debtor = iso20022.Party{Name: nameMizanCustomer, IBAN: e.orig, AgentBIC: bicMizan}
		ct.Creditor = iso20022.Party{Name: nameOther, IBAN: e.otherAcc, AgentBIC: bicOther}
	} else {
		c = e.other
		ct.Debtor = iso20022.Party{Name: nameOther, IBAN: e.otherAcc, AgentBIC: bicOther}
		ct.Creditor = iso20022.Party{Name: nameMizanCustomer, IBAN: custIBAN, AgentBIC: bicMizan}
	}
	body, err := iso20022.BuildCreditTransfer(ct)
	if err != nil {
		e.t.Fatal(err)
	}
	if code := e.do(c, "/v1/pacs008", body); code != http.StatusAccepted {
		e.t.Fatalf("pacs.008: HTTP %d", code)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if tx, ok := e.rail.Transfer(u); ok && tx.State == rail.StateSettled {
			break
		}
		if time.Now().After(deadline) {
			e.t.Fatal("transfer did not settle at the rail")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return transfer{uetr: u, e2e: ct.EndToEndID, minor: minor}
}

// railReturn returns a settled transfer: by Mizan for an inbound one, by
// the other bank for an outbound one.
func (e *env) railReturn(tr transfer, byMizan bool) {
	e.t.Helper()
	body, err := iso20022.BuildPaymentReturn(iso20022.PaymentReturn{MessageID: "RTR" + tr.uetr[:8],
		CreatedAt: time.Now().UTC().Truncate(time.Second), SettlementMethod: iso20022.SettleCLRG,
		OriginalEndToEndID: tr.e2e, OriginalUETR: tr.uetr, Amount: iso20022.Amount{Minor: tr.minor, Currency: "AED"}, ReasonCode: "AC01"})
	if err != nil {
		e.t.Fatal(err)
	}
	c := e.other
	if byMizan {
		c = e.mizan
	}
	if code := e.do(c, "/v1/pacs004", body); code != http.StatusAccepted {
		e.t.Fatalf("pacs.004: HTTP %d", code)
	}
}

// ---- ledger, as the payments service posts -----------------------------

func leg(acct string, side ledgerv1.EntrySide, amt int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountId: acct, Side: side, AmountMinor: amt, Currency: "AED"}
}

const (
	debit  = ledgerv1.EntrySide_ENTRY_SIDE_DEBIT
	credit = ledgerv1.EntrySide_ENTRY_SIDE_CREDIT
)

func (e *env) post(code, ref string, entries ...*ledgerv1.Entry) string {
	e.t.Helper()
	tx, err := e.payments.Post(e.as(), &ledgerv1.PostRequest{IdempotencyKey: uuid.NewString(), Code: code, ExternalRef: ref, Entries: entries})
	if err != nil {
		e.t.Fatalf("post %s: %v", code, err)
	}
	return tx.GetId()
}

// postIn credits the customer from the settlement account (payment_in).
func (e *env) postIn(ref string, amt int64) string {
	return e.post("payment_in", ref, leg(e.settle, debit, amt), leg(e.customer, credit, amt))
}

// outboundSettle holds and settles an outbound payment, as the saga does.
func (e *env) outboundSettle(ref string, amt int64) (hold, settle string) {
	e.t.Helper()
	h, err := e.payments.CreateHold(e.as(), &ledgerv1.CreateHoldRequest{IdempotencyKey: uuid.NewString(), Code: "payment_out",
		ExternalRef: ref, Entries: []*ledgerv1.Entry{leg(e.customer, debit, amt), leg(e.settle, credit, amt)}})
	if err != nil {
		e.t.Fatal(err)
	}
	s, err := e.payments.SettleHold(e.as(), &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(), Code: "payment_out",
		ExternalRef: ref, PendingId: h.GetId()})
	if err != nil {
		e.t.Fatal(err)
	}
	return h.GetId(), s.GetId()
}

func (e *env) closeDay() {
	e.t.Helper()
	err := db.WithIdentity(e.ctx, e.ldb.App, db.Identity{Service: "ledger", Actor: "system:eod"}, func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `SELECT ledger.close_business_day()`)
		return err
	})
	if err != nil {
		e.t.Fatalf("close day: %v", err)
	}
}

// ---- payments records ---------------------------------------------------

// pay is a payments row. Written as the superuser past the payments
// triggers (session_replication_role = replica), because these tests own
// the payments side; the table's CHECK constraints still apply, so every
// row has a shape the payments service could have produced.
type pay struct {
	id, kind, state, uetr, e2e string
	amount                     int64
	original, holdID, txnID    string
	reason                     string
}

func (e *env) insertPayment(p pay) string {
	e.t.Helper()
	if p.id == "" {
		p.id = uuid.NewString()
	}
	nul := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	var cust, debtor, creditor, payee, cpIBAN, cpName, cpBIC, rrc, railStatus any
	switch p.kind {
	case "outbound":
		cust, debtor, payee = e.custID, e.customer, uuid.NewString()
		cpIBAN, cpName, cpBIC = e.otherAcc, nameOther, bicOther
		if p.state == "settled" || p.state == "returned" {
			railStatus = "ACSC"
		}
	case "inbound":
		cpIBAN, cpName, cpBIC = e.otherAcc, nameOther, bicOther
		if p.state == "settled" {
			cust, creditor = e.custID, e.customer
		}
	case "return":
		cust, creditor, rrc = e.custID, e.customer, "AC01"
	}
	// An inbound payment names the Mizan IBAN its pacs.008 was sent to
	// (payments migration 00004: creditor_iban is set exactly for inbound).
	// One that moved money was screened first (payments_inbound_moved_was_screened).
	var crIBAN, scr, scrList *string
	if p.kind == "inbound" {
		v := mizanTestIBAN
		crIBAN = &v
		if p.state == "settled" || p.state == "held" || p.state == "returned" {
			c, l := "clear", "test-list-1"
			scr, scrList = &c, &l
		}
	}
	err := pgx.BeginFunc(e.ctx, e.d.paySuper, func(tx pgx.Tx) error {
		if _, err := tx.Exec(e.ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `
			INSERT INTO payments.payments (id, kind, state, amount_minor, currency, customer_id, debtor_account_id,
			  creditor_account_id, payee_id, counterparty_iban, counterparty_name, counterparty_agent_bic, uetr,
			  end_to_end_id, original_payment_id, return_reason_code, ledger_hold_id, ledger_txn_id, rail_status,
			  reason, creditor_iban, screening_status, screening_list_version, created_service, created_actor)
			VALUES ($1, $2, $3, $4, 'AED', $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22,
			  'payments', 'system:test')`,
			p.id, p.kind, p.state, p.amount, cust, debtor, creditor, payee, cpIBAN, cpName, cpBIC,
			nul(p.uetr), nul(p.e2e), nul(p.original), rrc, nul(p.holdID), nul(p.txnID), railStatus, nul(p.reason), crIBAN, scr, scrList)
		return err
	})
	if err != nil {
		e.t.Fatalf("insert payment: %v", err)
	}
	return p.id
}

// mizanTestIBAN is a valid Mizan IBAN for inbound rows (AE, bank 101).
var mizanTestIBAN = func() string {
	ib, err := iban.New("AE", iban.MizanBankCode, "0000000000000001")
	if err != nil {
		panic(err)
	}
	return ib.Electronic()
}()

// ---- the test -----------------------------------------------------------

func TestIntegrationReconciliation(t *testing.T) {
	d1 := time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	e := newEnv(t, d1)
	ctx := e.ctx

	// Day 1: a clean day.
	o1 := e.railSend(true, 10000)
	id := uuid.NewString()
	h, s := e.outboundSettle(id, 10000)
	e.insertPayment(pay{id: id, kind: "outbound", state: "settled", uetr: o1.uetr, e2e: o1.e2e, amount: 10000, holdID: h, txnID: s})

	i1 := e.railSend(false, 25000)
	id = uuid.NewString()
	e.insertPayment(pay{id: id, kind: "inbound", state: "settled", uetr: i1.uetr, e2e: i1.e2e, amount: 25000, txnID: e.postIn(id, 25000)})

	// Returned by Mizan (unknown account): not posted (payments decision 33).
	i2 := e.railSend(false, 7500)
	e.railReturn(i2, true)
	e.insertPayment(pay{kind: "inbound", state: "rejected", uetr: i2.uetr, e2e: i2.e2e, amount: 7500, reason: "account_not_found"})

	// Outbound returned by the other bank the same day.
	o2 := e.railSend(true, 4000)
	e.railReturn(o2, false)
	id = uuid.NewString()
	h, s = e.outboundSettle(id, 4000)
	rid := uuid.NewString()
	rtxn := e.post("payment_return", rid, leg(e.settle, debit, 4000), leg(e.customer, credit, 4000))
	e.insertPayment(pay{id: id, kind: "outbound", state: "returned", uetr: o2.uetr, e2e: o2.e2e, amount: 4000, holdID: h, txnID: s})
	e.insertPayment(pay{id: rid, kind: "return", state: "settled", amount: 4000, original: id, txnID: rtxn})

	t.Run("open day is not yet", func(t *testing.T) {
		if _, err := e.rec.Run(ctx, d1); !errors.Is(err, recon.ErrDayOpen) {
			t.Fatalf("run on an open day: %v", err)
		}
		_, err := e.rec.Reconcile(ctx, d1)
		if err == nil || !strings.HasPrefix(err.Error(), "not yet:") {
			t.Fatalf("eod outcome on an open day: %v", err)
		}
	})
	e.closeDay()

	var clean recon.Result
	t.Run("clean day has no breaks", func(t *testing.T) {
		var err error
		clean, err = e.rec.Run(ctx, d1)
		if err != nil {
			t.Fatal(err)
		}
		r := clean.Report
		if r.Breaks != 0 || r.Counts[recon.TypeMatched] != 2 || r.Counts[recon.TypeReturnedPair] != 2 {
			t.Fatalf("counts %v breaks %d\n%s", r.Counts, r.Breaks, clean.JSON)
		}
		if r.Statements != 2 || r.Rail["AED"].NetMinor != r.Ledger["AED"].NetMinor || r.Rail["AED"].NetMinor != 15000 {
			t.Fatalf("totals rail %+v ledger %+v statements %d", r.Rail, r.Ledger, r.Statements)
		}
		if !clean.Saved.New || clean.Saved.Version != 1 {
			t.Fatalf("saved %+v", clean.Saved)
		}
	})

	// Day 2: one of each break, and one matched payment.
	if err := e.rail.SetBusinessDate(d2); err != nil {
		t.Fatal(err)
	}
	// Amount mismatch: the rail credited 500.00, the ledger 50.00.
	i3 := e.railSend(false, 50000)
	id = uuid.NewString()
	e.insertPayment(pay{id: id, kind: "inbound", state: "settled", uetr: i3.uetr, e2e: i3.e2e, amount: 50000, txnID: e.postIn(id, 5000)})
	// Missing payment: settled at the rail, the callback never stored.
	i4 := e.railSend(false, 3300)
	// Missing on rail: payments and the ledger settled it, the rail did not.
	u5, _ := iso20022.NewUETR()
	id = uuid.NewString()
	h, s = e.outboundSettle(id, 6000)
	o3 := e.insertPayment(pay{id: id, kind: "outbound", state: "settled", uetr: u5, e2e: "E2E" + u5[:8], amount: 6000, holdID: h, txnID: s})
	// Ledger posting without payment.
	orphan := e.postIn(uuid.NewString(), 1200)
	// Missing posting: stored, not credited.
	i5 := e.railSend(false, 8000)
	e.insertPayment(pay{kind: "inbound", state: "created", uetr: i5.uetr, e2e: i5.e2e, amount: 8000})
	// Matched.
	i6 := e.railSend(false, 900)
	id = uuid.NewString()
	e.insertPayment(pay{id: id, kind: "inbound", state: "settled", uetr: i6.uetr, e2e: i6.e2e, amount: 900, txnID: e.postIn(id, 900)})
	e.closeDay()

	var day2 recon.Result
	t.Run("each break found exactly once", func(t *testing.T) {
		var err error
		day2, err = e.rec.Run(ctx, d2)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			recon.BreakAmountMismatch: i3.uetr, recon.BreakMissingPayment: i4.uetr, recon.BreakMissingOnRail: u5,
			recon.BreakMissingPosting: i5.uetr, recon.BreakLedgerWithoutPayment: "",
		}
		r := day2.Report
		if r.Breaks != 5 || r.Counts[recon.TypeMatched] != 1 || len(r.Items) != 6 {
			t.Fatalf("counts %v\n%s", r.Counts, day2.JSON)
		}
		for _, it := range r.Items {
			if it.Type == recon.TypeMatched {
				if it.UETR != i6.uetr {
					t.Errorf("matched %s", it.UETR)
				}
				continue
			}
			u, ok := want[it.Type]
			if !ok || r.Counts[it.Type] != 1 || it.UETR != u {
				t.Errorf("unexpected %+v", it)
			}
			if it.Type == recon.BreakLedgerWithoutPayment && (len(it.LedgerTxnIDs) != 1 || it.LedgerTxnIDs[0] != orphan) {
				t.Errorf("orphan posting %+v", it)
			}
			if it.Type == recon.BreakMissingOnRail && it.PaymentID != o3 {
				t.Errorf("missing on rail %+v", it)
			}
			if it.Type == recon.BreakAmountMismatch && (it.RailNetMinor != 50000 || it.LedgerNetMinor != 5000) {
				t.Errorf("mismatch %+v", it)
			}
		}
		bs, err := e.store.Breaks(ctx, d2)
		if err != nil || len(bs) != 5 {
			t.Fatalf("stored breaks %d %v", len(bs), err)
		}
		for _, b := range bs {
			if b.Status != recon.StatusOpen || b.FirstVersion != 1 || b.LastVersion != 1 {
				t.Errorf("stored %+v", b)
			}
		}
	})

	t.Run("re-runs give the same report and write nothing", func(t *testing.T) {
		for _, c := range []struct {
			d    time.Time
			prev recon.Result
		}{{d1, clean}, {d2, day2}} {
			again, err := e.rec.Run(ctx, c.d)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(again.JSON, c.prev.JSON) || again.SHA256 != c.prev.SHA256 || again.Saved.New || again.Saved.Version != 1 {
				t.Fatalf("%s: re-run differs: new=%v v%d\n%s", c.d.Format(time.DateOnly), again.Saved.New, again.Saved.Version, again.JSON)
			}
			stored, v, err := e.store.Latest(ctx, c.d)
			if err != nil || v != 1 || !bytes.Equal(stored, c.prev.JSON) {
				t.Fatalf("stored report v%d %v", v, err)
			}
		}
		au, err := e.store.Audit(ctx, d2)
		if err != nil || len(au) != 5 {
			t.Fatalf("audit %d %v", len(au), err)
		}
		for _, a := range au {
			if a.Action != recon.ActionOpened || a.Actor != recon.Actor {
				t.Errorf("audit %+v", a)
			}
		}
		out, err := e.rec.Reconcile(ctx, d2)
		if err != nil || !strings.Contains(out, "5 breaks") || !strings.Contains(out, "report v1") {
			t.Fatalf("eod outcome %q %v", out, err)
		}
	})

	t.Run("staff explain and resolve, audited", func(t *testing.T) {
		bs, _ := e.store.Breaks(ctx, d2)
		var mm recon.Break
		for _, b := range bs {
			if b.Type == recon.BreakAmountMismatch {
				mm = b
			}
		}
		if err := e.store.SetStatus(ctx, mm.ID, recon.StatusExplained, "system:recon", "x"); !errors.Is(err, recon.ErrBadRequest) {
			t.Fatalf("system actor: %v", err)
		}
		if err := e.store.SetStatus(ctx, mm.ID, recon.StatusResolved, "user:ops-1", ""); !errors.Is(err, recon.ErrBadRequest) {
			t.Fatalf("no reason: %v", err)
		}
		if err := e.store.SetStatus(ctx, mm.ID, recon.StatusExplained, "user:ops-1", "ledger posted 50.00, INC-12"); err != nil {
			t.Fatal(err)
		}
		if err := e.store.SetStatus(ctx, mm.ID, recon.StatusResolved, "user:ops-2", "corrected by INC-12"); err != nil {
			t.Fatal(err)
		}
		if err := e.store.SetStatus(ctx, mm.ID, recon.StatusOpen, "user:ops-2", "again"); !errors.Is(err, recon.ErrTransition) {
			t.Fatalf("resolved is final: %v", err)
		}
		// The database holds the same rules for the app role.
		if _, err := e.d.reconApp.Exec(ctx, `UPDATE recon.breaks SET status = 'open', status_actor = 'user:x' WHERE id = $1`, mm.ID); err == nil {
			t.Fatal("app reopened a resolved break")
		}
		if _, err := e.d.reconApp.Exec(ctx, `UPDATE recon.breaks SET rail_net_minor = 1 WHERE id = $1`, mm.ID); err == nil {
			t.Fatal("app rewrote a break")
		}
		if _, err := e.d.reconApp.Exec(ctx, `DELETE FROM recon.breaks WHERE id = $1`, mm.ID); err == nil {
			t.Fatal("app deleted a break")
		}
		if _, err := e.d.reconOwner.Exec(ctx, `UPDATE recon.reports SET summary = 'x'`); err == nil {
			t.Fatal("owner changed a report")
		}
		au, _ := e.store.Audit(ctx, d2)
		got := au[len(au)-2:]
		if got[0].Action != recon.ActionExplained || got[0].Actor != "user:ops-1" || got[0].From != recon.StatusOpen ||
			got[1].Action != recon.ActionResolved || got[1].Actor != "user:ops-2" || got[1].Reason != "corrected by INC-12" {
			t.Fatalf("audit %+v", got)
		}
	})

	t.Run("a late payment record changes the report and clears the old break", func(t *testing.T) {
		// Payments' recovery stores the missed inbound late; nothing is posted yet.
		e.insertPayment(pay{kind: "inbound", state: "created", uetr: i4.uetr, e2e: i4.e2e, amount: 3300})
		res, err := e.rec.Run(ctx, d2)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Saved.New || res.Saved.Version != 2 || res.Report.Counts[recon.BreakMissingPayment] != 0 ||
			res.Report.Counts[recon.BreakMissingPosting] != 2 {
			t.Fatalf("v%d new=%v counts %v", res.Saved.Version, res.Saved.New, res.Report.Counts)
		}
		bs, _ := e.store.Breaks(ctx, d2)
		st := map[string]string{}
		for _, b := range bs {
			st[b.Key] = b.Status
		}
		if st["missing_payment:uetr:"+i4.uetr] != recon.StatusCleared || st["missing_posting:uetr:"+i4.uetr] != recon.StatusOpen ||
			st["amount_mismatch:uetr:"+i3.uetr] != recon.StatusResolved || len(bs) != 6 {
			t.Fatalf("statuses %v", st)
		}
	})

	t.Run("payments answers recon only", func(t *testing.T) {
		req := &paymentsv1.ListPaymentsForReconciliationRequest{Uetrs: []string{o1.uetr, i1.uetr}}
		md := metadata.AppendToOutgoingContext(ctx, "x-mizan-actor", recon.Actor)
		resp, err := e.paymentsAs(recon.Service).ListPaymentsForReconciliation(md, req)
		if err != nil || len(resp.GetPayments()) != 2 {
			t.Fatalf("recon: %v %v", resp, err)
		}
		for _, cn := range []string{"api", "console", "prove", "eod", "statements", "payments"} {
			_, err := e.paymentsAs(cn).ListPaymentsForReconciliation(md, req)
			if status.Code(err) != codes.PermissionDenied {
				t.Errorf("%s: %v", cn, err)
			}
		}
	})

	t.Run("audit chain verifies", func(t *testing.T) {
		rows, err := e.d.reconAudit.Query(ctx, `SELECT problem FROM recon.verify_audit()`)
		if err != nil {
			t.Fatal(err)
		}
		probs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(probs) != 0 {
			t.Fatalf("verify_audit: %v %v", probs, err)
		}
	})

	t.Run("no personal data in reports, breaks or logs", func(t *testing.T) {
		var stored []string
		rows, err := e.d.reconOwner.Query(ctx, `SELECT report FROM recon.reports UNION ALL SELECT row_to_json(b)::text FROM recon.breaks b
			UNION ALL SELECT row_to_json(a)::text FROM recon.audit_log a`)
		if err != nil {
			t.Fatal(err)
		}
		if stored, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			t.Fatal(err)
		}
		all := strings.Join(stored, "\n") + string(clean.JSON) + string(day2.JSON) + e.logs.String()
		if !strings.Contains(e.logs.String(), "reconciliation break") {
			t.Fatal("no break was logged")
		}
		for _, s := range []string{e.orig, e.custIBAN, e.otherAcc, e.orig[len(e.orig)-8:], e.custIBAN[len(e.custIBAN)-8:],
			nameMizanCustomer, nameOther, "Layla", "Omar"} {
			if strings.Contains(all, s) {
				t.Errorf("found %q", s)
			}
		}
	})
}

// TestIntegrationRailStatementFailures: an account the rail never saw is an
// empty statement; a rail that answers badly is an error that names the
// account masked only.
// An inbound payment to a Mizan IBAN that is in no configured list is on the
// participant-wide statement, read with the read-only certificate, and is
// matched; the per-account mode cannot see it.
func TestIntegrationParticipantWideStatement(t *testing.T) {
	d1 := time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC)
	e := newEnv(t, d1)
	unlisted := ibanOf(t, "999", "09") // a Mizan IBAN nobody configured

	o1 := e.railSend(true, 10000)
	id := uuid.NewString()
	h, s := e.outboundSettle(id, 10000)
	e.insertPayment(pay{id: id, kind: "outbound", state: "settled", uetr: o1.uetr, e2e: o1.e2e, amount: 10000, holdID: h, txnID: s})
	i1 := e.railSendTo(false, 25000, unlisted)
	id = uuid.NewString()
	e.insertPayment(pay{id: id, kind: "inbound", state: "settled", uetr: i1.uetr, e2e: i1.e2e, amount: 25000, txnID: e.postIn(id, 25000)})
	e.closeDay()

	perAccount, err := e.rec.Run(e.ctx, d1) // e.rec reads e.orig and e.custIBAN only
	if err != nil {
		t.Fatal(err)
	}
	if perAccount.Report.Breaks == 0 {
		t.Fatalf("the per-account mode saw an inbound to an unlisted IBAN:\n%s", perAccount.JSON)
	}

	wide := *e.rec
	wide.Rail = recon.RailStatements{BaseURL: e.railURL, Client: e.reader, Currency: "AED"}
	res, err := wide.Run(e.ctx, d1)
	if err != nil {
		t.Fatal(err)
	}
	r := res.Report
	if r.Breaks != 0 || r.Counts[recon.TypeMatched] != 2 || r.Statements != 1 || r.Rail["AED"].NetMinor != 15000 || r.Ledger["AED"].NetMinor != 15000 {
		t.Fatalf("participant-wide run: counts %v breaks %d statements %d\n%s", r.Counts, r.Breaks, r.Statements, res.JSON)
	}
}

func TestIntegrationRailStatementFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("integration")
	}
	ca := mtlstest.NewCA(t, "rail CA")
	railFiles := ca.Issue("simulators")
	r, err := rail.New(rail.Config{Seed: 1, TLS: railFiles, Logger: slog.New(slog.DiscardHandler),
		Participants: []rail.Participant{{BIC: bicMizan, Name: "payments"}, {BIC: bicOther, Name: "otherbank"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	cfg, _ := mtls.ServerConfig(railFiles)
	srv := httptest.NewUnstartedServer(r.Handler())
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	tc, _ := mtls.ClientConfig(ca.Issue("payments"), "simulators")
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}
	acct := ibanOf(t, "999", "77")
	sts, err := recon.RailStatements{BaseURL: srv.URL, Client: c, Accounts: []string{acct}}.Statements(context.Background(), r.BusinessDate())
	if err != nil || len(sts) != 0 {
		t.Fatalf("unknown account: %v %v", sts, err)
	}
	stranger, _ := mtls.ClientConfig(ca.Issue("stranger"), "simulators")
	_, err = recon.RailStatements{BaseURL: srv.URL, Client: &http.Client{Transport: &http.Transport{TLSClientConfig: stranger}},
		Accounts: []string{acct}}.Statements(context.Background(), r.BusinessDate())
	if err == nil || strings.Contains(err.Error(), acct) || strings.Contains(err.Error(), acct[len(acct)-8:]) {
		t.Fatalf("refused statement: %v", err)
	}
}
