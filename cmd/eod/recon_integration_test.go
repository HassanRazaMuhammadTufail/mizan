package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	ledgerstore "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

const testPW = "test-only-password"

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate source file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// cluster is one Postgres with the ledger, eod and recon databases, built as
// every environment builds them: bootstrap SQL as a superuser, goose
// migrations as each owner, logins that are plain members of one group.
type cluster struct {
	ledgerApp, ledgerOwner, ledgerReader, ledgerAuditor, eodApp, reconApp *pgxpool.Pool
}

func startCluster(t *testing.T) cluster {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	root := repoRoot(t)
	initDir := filepath.Join(root, "deploy", "postgres", "init")
	ctr, err := tcpostgres.Run(ctx, ledgertest.Image,
		tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("test"),
		tcpostgres.WithOrderedInitScripts(filepath.Join(initDir, "01-databases.sql"), filepath.Join(initDir, "02-ledger-roles.sql"),
			filepath.Join(initDir, "07-eod-roles.sql"), filepath.Join(initDir, "10-recon-roles.sql")),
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
	super := open("postgres", "test", "postgres")
	for _, q := range []string{
		fmt.Sprintf("ALTER ROLE mizan_ledger_migrate PASSWORD '%s'", testPW),
		fmt.Sprintf("ALTER ROLE mizan_eod_migrate PASSWORD '%s'", testPW),
		fmt.Sprintf("ALTER ROLE mizan_eod_app_login PASSWORD '%s'", testPW),
		fmt.Sprintf("ALTER ROLE mizan_recon_migrate PASSWORD '%s'", testPW),
		fmt.Sprintf("CREATE ROLE ledger_svc LOGIN PASSWORD '%s' IN ROLE mizan_ledger_app", testPW),
		fmt.Sprintf("CREATE ROLE eod_ledger_read LOGIN PASSWORD '%s' IN ROLE mizan_ledger_reader", testPW),
		fmt.Sprintf("CREATE ROLE ledger_audit LOGIN PASSWORD '%s' IN ROLE mizan_ledger_auditor", testPW),
		fmt.Sprintf("CREATE ROLE recon_svc LOGIN PASSWORD '%s' IN ROLE mizan_recon_app", testPW),
	} {
		if _, err := super.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range [][2]string{{"mizan_ledger_migrate", "ledger"}, {"mizan_eod_migrate", "eod"}, {"mizan_recon_migrate", "recon"}} {
		mdb, err := sql.Open("pgx", dsn(m[0], testPW, m[1]))
		if err != nil {
			t.Fatal(err)
		}
		prov, err := goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join(root, "migrations", m[1])))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := prov.Up(ctx); err != nil {
			t.Fatalf("migrate %s: %v", m[1], err)
		}
		_ = mdb.Close()
	}
	return cluster{
		ledgerApp: open("ledger_svc", testPW, "ledger"), ledgerOwner: open("mizan_ledger_migrate", testPW, "ledger"),
		ledgerReader: open("eod_ledger_read", testPW, "ledger"), ledgerAuditor: open("ledger_audit", testPW, "ledger"),
		eodApp: open("mizan_eod_app_login", testPW, "eod"), reconApp: open("recon_svc", testPW, "recon"),
	}
}

// oneStatement is the rail: one camt.053 for the date with a credit of
// 33.00 AED that no payment and no ledger posting explains (a missed
// inbound, missing_payment).
type oneStatement struct{ uetr string }

func (s oneStatement) Statements(_ context.Context, d time.Time) ([]iso20022.Statement, error) {
	return []iso20022.Statement{{MessageID: "CAMT1", StatementID: "S1", AccountIBAN: ibanOK, Currency: "AED",
		Entries: []iso20022.Entry{{Amount: iso20022.Amount{Minor: 3300, Currency: "AED"}, Indicator: iso20022.Credit,
			BookingDate: d, ValueDate: d, EndToEndID: "E2E1", UETR: s.uetr}}}}, nil
}

// noPayments is payments with no record of anything.
type noPayments struct{}

func (noPayments) Lookup(context.Context, []string, []string) ([]recon.Payment, error) {
	return nil, nil
}

// rpcCloser closes the day with the ledger's CloseBusinessDay, as eod.
type rpcCloser struct{ ledger ledgerv1.LedgerServiceClient }

func (c rpcCloser) CloseDay(ctx context.Context, d time.Time) error {
	_, err := c.ledger.CloseBusinessDay(metadata.AppendToOutgoingContext(ctx, ledgersvc.ActorHeader, "system:eod"),
		&ledgerv1.CloseBusinessDayRequest{BusinessDate: &date.Date{Year: int32(d.Year()), Month: int32(d.Month()), Day: int32(d.Day())}}) //nolint:gosec // calendar fields fit
	return err
}

// TestIntegrationEODReconcilesToSuspense runs end of day with the reconciler
// built as cmd/eod builds it, against the real ledger (its gRPC service over
// mutual TLS with the shipped policy and migrations, recon_suspense and
// suspense:recon:AED included) and recon's real database. The rail shows a
// credit nothing explains; the reconcile step proposes it for suspense, a
// staff checker approves it, and it is posted from the settlement account to
// suspense:recon:AED with recon_suspense. The ledger verifies clean.
func TestIntegrationEODReconcilesToSuspense(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	quiet := slog.New(slog.DiscardHandler)
	ca := mtlstest.NewCA(t, "eod recon test CA")
	scfg, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	srv := ledgersvc.NewGRPCServer(ledgersvc.New(ledgerstore.New(c.ledgerApp), ledgersvc.CertIdentity{}, quiet),
		ledgersvc.ServerOptions{Credentials: credentials.NewTLS(scfg), Policy: ledgersvc.LedgerPolicy(), Caller: ledgersvc.CertService, Logger: quiet})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(sc)
	})
	client := func(name string) ledgerv1.LedgerServiceClient {
		t.Helper()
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
	accountID := func(code string) string {
		t.Helper()
		var id string
		if err := c.ledgerOwner.QueryRow(ctx, `SELECT id::text FROM ledger.accounts WHERE code = $1`, code).Scan(&id); err != nil {
			t.Fatalf("account %s: %v", code, err)
		}
		return id
	}
	settle, susp := accountID("settlement:aani:AED"), accountID("suspense:recon:AED")
	d := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	if _, err := c.ledgerOwner.Exec(ctx, `UPDATE ledger.business_days SET business_date = $1 WHERE status = 'open'`, d); err != nil {
		t.Fatal(err)
	}

	uetr, err := iso20022.NewUETR()
	if err != nil {
		t.Fatal(err)
	}
	asRecon := client(recon.Service)
	rec := newReconciler(reconParts{Rail: oneStatement{uetr: uetr}, Payments: noPayments{}, Ledger: asRecon, Pool: c.reconApp,
		SettlementAccountID: settle, SuspenseAccountID: susp, Currency: "AED", Logger: quiet})
	rec.Poll = 100 * time.Millisecond
	cfg := eod.Config{Ledger: eod.PGLedgerView{Pool: c.ledgerReader}, Closer: rpcCloser{ledger: client("eod")},
		Reconciler: rec, SkipSeal: true, Poll: 100 * time.Millisecond}
	o, err := eod.New(eod.PGStore{Pool: c.eodApp}, cfg.Plan, eod.Options{Owner: "orch-recon", LeaseTTL: 30 * time.Second,
		Backoff: 50 * time.Millisecond, MaxWait: time.Minute, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := o.Run(ctx, d)
	if err != nil || !rep.Complete {
		t.Fatalf("eod: %v %+v", err, rep)
	}
	var outcome string
	for _, s := range rep.Steps {
		if s.Step == eod.StepReconcile {
			outcome = s.Outcome
		}
	}
	if eod.IsNotBuilt(outcome) || !strings.Contains(outcome, "1 break") || !strings.Contains(outcome, "suspense: 1 proposed, 0 posted") {
		t.Fatalf("reconcile outcome %q", outcome)
	}
	for _, n := range rep.NotBuilt {
		if n == eod.StepReconcile {
			t.Errorf("reconcile listed as not built: %v", rep.NotBuilt)
		}
	}

	// A staff checker approves the system's proposal; it posts.
	items, err := rec.Suspense.Items(ctx, false)
	if err != nil || len(items) != 1 || items[0].BreakType != recon.BreakMissingPayment || items[0].AmountMinor != 3300 ||
		items[0].ProposedBy != recon.Actor {
		t.Fatalf("items %+v %v", items, err)
	}
	it, err := rec.Suspense.Approve(ctx, items[0].ID, "user:ops-1", "missed inbound, INC-41")
	if err != nil || it.Status != recon.SuspensePosted {
		t.Fatalf("approve %+v %v", it, err)
	}

	// The ledger: one recon_suspense transaction, posted by recon, debiting
	// settlement and crediting suspense:recon:AED with 33.00.
	var n int
	var service, actor string
	err = c.ledgerOwner.QueryRow(ctx, `SELECT count(*) OVER (), initiated_service, initiated_actor FROM ledger.transactions
		WHERE code = 'recon_suspense' AND external_ref = $1`, it.BreakID).Scan(&n, &service, &actor)
	if err != nil || n != 1 || service != recon.Service || actor != "user:ops-1" {
		t.Fatalf("recon_suspense transactions: n=%d service=%s actor=%s %v", n, service, actor, err)
	}
	balance := func(acct string) (debits, credits int64) {
		t.Helper()
		if err := c.ledgerOwner.QueryRow(ctx, `SELECT debits_posted, credits_posted FROM ledger.accounts WHERE id = $1`, acct).
			Scan(&debits, &credits); err != nil {
			t.Fatal(err)
		}
		return debits, credits
	}
	if dr, cr := balance(settle); dr != 3300 || cr != 0 {
		t.Errorf("settlement debits %d credits %d", dr, cr)
	}
	if dr, cr := balance(susp); dr != 0 || cr != 3300 {
		t.Errorf("suspense:recon:AED debits %d credits %d", dr, cr)
	}

	// The next run of the step changes nothing.
	again, err := rec.Reconcile(ctx, d)
	if err != nil || !strings.Contains(again, "suspense: 0 proposed, 0 posted, 0 withdrawn, 0 cleared") {
		t.Errorf("rerun %q %v", again, err)
	}

	// recon cannot use its certificate for anything else: no other code
	// (the database), no other RPC (the policy).
	_, err = asRecon.Post(metadata.AppendToOutgoingContext(ctx, ledgersvc.ActorHeader, recon.Actor), &ledgerv1.PostRequest{
		IdempotencyKey: uuid.NewString(), Code: "payment_in", Entries: []*ledgerv1.Entry{
			{AccountId: settle, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 100, Currency: "AED"},
			{AccountId: susp, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: 100, Currency: "AED"}}})
	if err == nil {
		t.Error("recon posted payment_in")
	}
	if _, err := asRecon.OpenAccount(metadata.AppendToOutgoingContext(ctx, ledgersvc.ActorHeader, recon.Actor),
		&ledgerv1.OpenAccountRequest{Code: "suspense:x:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SUSPENSE, Currency: "AED"}); err == nil {
		t.Error("recon opened an account")
	}

	// The ledger's own invariants: every transaction balances, balances
	// match entries, the audit chain and seals hold.
	rows, err := c.ledgerAuditor.Query(ctx, `SELECT problem || ' ' || coalesce(subject, '') FROM ledger.verify_ledger()`)
	if err != nil {
		t.Fatal(err)
	}
	if probs, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(probs) != 0 {
		t.Errorf("verify_ledger: %v %v", probs, err)
	}
}
