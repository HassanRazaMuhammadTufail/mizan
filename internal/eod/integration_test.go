package eod_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/seal"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/worker"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

const pw = "test-only-password"

type cluster struct {
	ledgerApp, ledgerOwner, ledgerReader, eodApp, super *pgxpool.Pool
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate source file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// startCluster runs one Postgres with the ledger and eod databases, built
// the way every environment builds them: bootstrap SQL as a superuser,
// goose migrations as each owner, and logins that are plain members of one
// group role each.
func startCluster(t *testing.T) cluster {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	root := repoRoot(t)
	ctr, err := tcpostgres.Run(ctx, ledgertest.Image,
		tcpostgres.WithUsername("test"), tcpostgres.WithPassword("test"),
		// The second "ready" line (the first is the init server's) and the port.
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithDeadline(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })

	initDir := filepath.Join(root, "deploy", "postgres", "init")
	for _, f := range []string{"01-databases.sql", "02-ledger-roles.sql", "07-eod-roles.sql", "07-eod-roles.sql"} { // 07 twice: it must be rerunnable
		if err := ctr.CopyFileToContainer(ctx, filepath.Join(initDir, f), "/tmp/"+f, 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, err := ctr.Exec(ctx, []string{"psql", "-U", "test", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-q", "-f", "/tmp/" + f})
		if err != nil || code != 0 {
			b := new(strings.Builder)
			if out != nil {
				buf := make([]byte, 8192)
				n, _ := out.Read(buf)
				b.Write(buf[:n])
			}
			t.Fatalf("bootstrap %s: code=%d err=%v out=%s", f, code, err, b)
		}
	}
	superDSN, err := ctr.ConnectionString(ctx, "sslmode=disable", "dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	sdb, err := sql.Open("pgx", superDSN)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		fmt.Sprintf("ALTER ROLE mizan_ledger_migrate PASSWORD '%s'", pw),
		fmt.Sprintf("ALTER ROLE mizan_eod_migrate PASSWORD '%s'", pw),
		fmt.Sprintf("ALTER ROLE mizan_eod_app_login PASSWORD '%s'", pw),
		fmt.Sprintf("CREATE ROLE ledger_svc LOGIN PASSWORD '%s' IN ROLE mizan_ledger_app", pw),
		fmt.Sprintf("CREATE ROLE eod_ledger_read LOGIN PASSWORD '%s' IN ROLE mizan_ledger_reader", pw),
	} {
		if _, err := sdb.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = sdb.Close()

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := func(user, dbname string) string {
		return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable", user, pw, host, port.Port(), dbname)
	}
	for _, m := range [][2]string{{"mizan_ledger_migrate", "ledger"}, {"mizan_eod_migrate", "eod"}} {
		mdb, err := sql.Open("pgx", dsn(m[0], m[1]))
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
	open := func(d string) *pgxpool.Pool {
		p, err := db.Open(ctx, db.Config{DSN: d, AllowInsecureForTests: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	return cluster{
		ledgerApp: open(dsn("ledger_svc", "ledger")), ledgerOwner: open(dsn("mizan_ledger_migrate", "ledger")),
		ledgerReader: open(dsn("eod_ledger_read", "ledger")), eodApp: open(dsn("mizan_eod_app_login", "eod")),
		super: open(strings.Replace(superDSN, "dbname=postgres", "dbname=eod", 1)),
	}
}

func TestIntegration(t *testing.T) {
	c := startCluster(t)
	t.Run("run log", func(t *testing.T) { testRunLog(t, c) })
	t.Run("real ledger end of day", func(t *testing.T) { testRealLedger(t, c) })
}

func testRunLog(t *testing.T, c cluster) {
	ctx := context.Background()
	st := eod.PGStore{Pool: c.eodApp}
	d, _ := eod.ParseDate("2027-05-04")
	steps := []string{"a", "b"}

	// Eight orchestrators race for the date: exactly one gets it.
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.Acquire(ctx, d, fmt.Sprintf("orch-%d", i), steps, time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d orchestrators got the lease", wins.Load())
	}
	var owner string
	if err := c.eodApp.QueryRow(ctx, `SELECT lease_owner FROM eod.runs WHERE business_date = $1`, d).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if n, err := st.Begin(ctx, d, owner, "a"); n != 1 || err != nil {
		t.Fatalf("begin %d %v", n, err)
	}
	if err := st.Fail(ctx, d, owner, "a", "rail file missing", true); err != nil {
		t.Fatal(err)
	}
	// Not the holder: refused.
	if _, err := st.Begin(ctx, d, "orch-x", "b"); !errors.Is(err, eod.ErrLeaseLost) {
		t.Errorf("a non-holder wrote: %v", err)
	}
	// No override while the lease is live.
	if err := st.MarkDone(ctx, d, "a", "user:ops-1", "settled by hand"); !errors.Is(err, eod.ErrRunInProgress) {
		t.Errorf("override under a live lease: %v", err)
	}
	// The holder dies; its lease expires; a successor takes over and the
	// stale holder can no longer write.
	if _, err := c.super.Exec(ctx, `UPDATE eod.runs SET lease_until = now() - interval '1 second' WHERE business_date = $1`, d); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.Acquire(ctx, d, "orch-new", steps, time.Minute); !ok || err != nil {
		t.Fatalf("takeover %v %v", ok, err)
	}
	if err := st.Finish(ctx, d, owner, "b", "late"); !errors.Is(err, eod.ErrLeaseLost) {
		t.Errorf("stale holder wrote after takeover: %v", err)
	}
	if err := st.Release(ctx, d, "orch-new"); err != nil {
		t.Fatal(err)
	}

	// Operator overrides are audited in the same transaction.
	if err := st.MarkDone(ctx, d, "a", "system:eod", "settled by hand"); !errors.Is(err, eod.ErrBadRequest) {
		t.Errorf("a system actor marked a step done: %v", err)
	}
	if err := st.MarkDone(ctx, d, "a", "user:ops-1", "settled by hand, INC-9"); err != nil {
		t.Fatal(err)
	}
	if err := st.Rerun(ctx, d, "a", "user:ops-2", "redo after the fix"); err != nil {
		t.Fatal(err)
	}
	au, err := st.Audit(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if len(au) != 2 || au[0].Action != eod.ActionMarkDone || au[0].Actor != "user:ops-1" || au[0].From != eod.Failed ||
		au[0].Reason != "settled by hand, INC-9" || au[1].Action != eod.ActionRerun || au[1].From != eod.Done {
		t.Errorf("audit %+v", au)
	}
	var svc string
	if err := c.super.QueryRow(ctx, `SELECT service FROM eod.audit_log ORDER BY seq LIMIT 1`).Scan(&svc); err != nil || svc != "eod" {
		t.Errorf("audit service %q %v", svc, err)
	}
	rows, err := c.super.Query(ctx, `SELECT problem FROM eod.verify_audit()`)
	if err != nil {
		t.Fatal(err)
	}
	if probs, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(probs) != 0 {
		t.Errorf("audit chain: %v %v", probs, err)
	}
	// The app cannot rewrite history.
	if _, err := c.eodApp.Exec(ctx, `DELETE FROM eod.steps`); err == nil {
		t.Error("the app role deleted run log rows")
	}
	if _, err := c.eodApp.Exec(ctx, `UPDATE eod.audit_log SET subject = 'x'`); err == nil {
		t.Error("the app role changed the audit log")
	}
}

func actor(a string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), service.ActorHeader, a)
}

const (
	debit  = ledgerv1.EntrySide_ENTRY_SIDE_DEBIT
	credit = ledgerv1.EntrySide_ENTRY_SIDE_CREDIT
)

func leg(acct string, side ledgerv1.EntrySide, amt int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountId: acct, Side: side, AmountMinor: amt, Currency: "AED"}
}

// hmacSigner stands in for OpenBao transit.
type hmacSigner struct{}

func (hmacSigner) Sign(_ context.Context, digest []byte) (string, int, error) {
	m := hmac.New(sha256.New, []byte("test-key"))
	m.Write(digest)
	return seal.FormatSignature(1, m.Sum(nil)), 1, nil
}

func (s hmacSigner) Verify(ctx context.Context, digest []byte, sig string) (bool, error) {
	want, _, _ := s.Sign(ctx, digest)
	return hmac.Equal([]byte(want), []byte(sig)), nil
}

// ledgerCloser closes a day through the ledger's own day-close job, run in
// process, and only if the day asked for is the open one: the stand-in for
// a CloseBusinessDay(business_date) RPC.
type ledgerCloser struct {
	view   eod.PGLedgerView
	runner *worker.Runner
	job    *worker.CloseBusinessDay
	after  func() // test hook, after the ledger closed the day
}

func (l ledgerCloser) CloseDay(ctx context.Context, d time.Time) error {
	open, err := l.view.OpenBusinessDate(ctx)
	if err != nil || !open.Equal(d) {
		return err
	}
	l.job.Trigger()
	if err := l.runner.RunOnce(ctx, l.job); err != nil {
		return err
	}
	if l.after != nil {
		l.after()
	}
	return nil
}

// accruer stands in for the product engine: one profit accrual per day,
// keyed like the Wakala accrual, as service "product".
type accruer struct {
	ledger          ledgerv1.LedgerServiceClient
	expense, savers string
}

func (a accruer) RunDay(_ context.Context, d time.Time) (string, error) {
	tx, err := a.ledger.Post(actor("system:product"), &ledgerv1.PostRequest{
		IdempotencyKey: "wakala_savings:" + a.savers + ":accrual:" + eod.DateString(d), Code: "profit_accrual",
		Description: "expected profit", Entries: []*ledgerv1.Entry{leg(a.expense, debit, 89), leg(a.savers, credit, 89)}})
	if err != nil {
		return "", err
	}
	return "1 accrual, transaction " + tx.GetId(), nil
}

// dyingStore is the run log of a process that dies when kill is called.
type dyingStore struct {
	eod.PGStore
	dead atomic.Bool
}

var errDead = errors.New("process died")

func (s *dyingStore) Begin(ctx context.Context, d time.Time, o, step string) (int, error) {
	if s.dead.Load() {
		return 0, errDead
	}
	return s.PGStore.Begin(ctx, d, o, step)
}

func (s *dyingStore) Finish(ctx context.Context, d time.Time, o, step, out string) error {
	if s.dead.Load() {
		return errDead
	}
	return s.PGStore.Finish(ctx, d, o, step, out)
}

func (s *dyingStore) Retrying(ctx context.Context, d time.Time, o, step, m string) error {
	if s.dead.Load() {
		return errDead
	}
	return s.PGStore.Retrying(ctx, d, o, step, m)
}

func (s *dyingStore) Fail(ctx context.Context, d time.Time, o, step, m string, p bool) error {
	if s.dead.Load() {
		return errDead
	}
	return s.PGStore.Fail(ctx, d, o, step, m, p)
}

func (s *dyingStore) Release(ctx context.Context, d time.Time, o string) error {
	if s.dead.Load() {
		return errDead
	}
	return s.PGStore.Release(ctx, d, o)
}

func (s *dyingStore) Acquire(ctx context.Context, d time.Time, o string, st []string, ttl time.Duration) (bool, error) {
	if s.dead.Load() {
		return false, errDead
	}
	return s.PGStore.Acquire(ctx, d, o, st, ttl)
}

// testRealLedger runs end of day against the real ledger: the gRPC service
// over mutual TLS with its policy, its day-close job with a seal signer, its
// hold-expiry job, and the statements generator as service "statements".
// The orchestrator dies right after the ledger closed the month's last day
// and before the log recorded it; the rerun does not close another day,
// posts nothing twice and writes the month's statements.
func testRealLedger(t *testing.T, c cluster) {
	ctx := context.Background()
	quiet := slog.New(slog.DiscardHandler)
	ca := mtlstest.NewCA(t, "test CA")
	scfg, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(store.New(c.ledgerApp), service.CertIdentity{}, quiet)
	srv := service.NewGRPCServer(svc, service.ServerOptions{Credentials: credentials.NewTLS(scfg),
		Policy: service.LedgerPolicy(), Caller: service.CertService, Logger: quiet})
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
		cl, conn, err := statements.Dial(ln.Addr().String(), credentials.NewTLS(cfg))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return cl
	}
	prove, payments, product := client("prove"), client("payments"), client("product")

	openAcct := func(r *ledgerv1.OpenAccountRequest) string {
		t.Helper()
		a, err := prove.OpenAccount(actor("system:eod-test"), r)
		if err != nil {
			t.Fatalf("open %s: %v", r.GetCode(), err)
		}
		return a.GetId()
	}
	aani := openAcct(&ledgerv1.OpenAccountRequest{Code: "settlement:eod-aani:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"})
	cards := openAcct(&ledgerv1.OpenAccountRequest{Code: "settlement:eod-cards:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"})
	expense := openAcct(&ledgerv1.OpenAccountRequest{Code: "expense:profit:eod-test:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_EXPENSE,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_EXPENSE, Currency: "AED"})
	customer := func() string {
		id := uuid.NewString()
		return openAcct(&ledgerv1.OpenAccountRequest{Code: "cust:" + id + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED", CustomerId: id, ProductCode: "current",
			BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS})
	}
	a, b := customer(), customer()
	post := func(code string, entries ...*ledgerv1.Entry) {
		t.Helper()
		if _, err := payments.Post(actor("system:eod-test"), &ledgerv1.PostRequest{IdempotencyKey: uuid.NewString(), Code: code, Entries: entries}); err != nil {
			t.Fatalf("post %s: %v", code, err)
		}
	}
	if _, err := c.ledgerOwner.Exec(ctx, `UPDATE ledger.business_days SET business_date = '2026-01-30' WHERE status = 'open'`); err != nil {
		t.Fatal(err)
	}

	// The ledger's own background jobs: hold expiry runs on its own; the day
	// close is Manual and triggered by the orchestrator, and signs the seal.
	sealer, err := seal.NewSealer(hmacSigner{}, seal.DefaultKey, quiet)
	if err != nil {
		t.Fatal(err)
	}
	closeJob, err := worker.NewCloseBusinessDay(worker.Manual{}, time.Hour, sealer)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := worker.NewRunner(c.ledgerApp, worker.Options{Logger: quiet}, worker.ExpireHolds{Every: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	wctx, stopWorkers := context.WithCancel(ctx)
	workersDone := make(chan struct{})
	go func() { defer close(workersDone); _ = runner.Run(wctx) }()
	t.Cleanup(func() { stopWorkers(); <-workersDone })

	view := eod.PGLedgerView{Pool: c.ledgerReader}
	dir := t.TempDir()
	gen := &statements.Generator{Ledger: client("statements"),
		Now: func() time.Time { return time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC) }}
	closer := ledgerCloser{view: view, runner: runner, job: closeJob}
	cfg := eod.Config{Ledger: view, Closer: &closer, Product: accruer{ledger: product, expense: expense, savers: a},
		Statements: &eod.StatementsJob{Generator: gen, Dir: dir}, Poll: 100 * time.Millisecond}
	pg := eod.PGStore{Pool: c.eodApp}
	orch := func(s eod.Store, owner string) *eod.Orchestrator {
		o, err := eod.New(s, cfg.Plan, eod.Options{Owner: owner, LeaseTTL: 30 * time.Second, Backoff: 50 * time.Millisecond, MaxWait: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	openDay := func() string {
		d, err := view.OpenBusinessDate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return eod.DateString(d)
	}

	// 30 January: an ordinary day.
	post("payment_in", leg(aani, debit, 100000), leg(a, credit, 100000))
	jan30, _ := eod.ParseDate("2026-01-30")
	rep, err := orch(pg, "orch-a").Run(ctx, jan30)
	if err != nil || !rep.Complete {
		t.Fatalf("eod 2026-01-30: %v %+v", err, rep)
	}
	if openDay() != "2026-01-31" {
		t.Fatalf("open day %s after closing 30 January", openDay())
	}
	if len(rep.Steps) != 7 || fmt.Sprint(rep.NotBuilt) != "[reconcile]" {
		t.Errorf("report %+v", rep)
	}

	// 31 January, the last day of the month: a transfer and a hold that
	// expires before the close.
	post("transfer", leg(a, debit, 2500), leg(b, credit, 2500))
	if _, err := payments.CreateHold(actor("system:eod-test"), &ledgerv1.CreateHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth",
		Description: "expires today", ExpiresAt: timestamppb.New(time.Now().Add(time.Second)),
		Entries: []*ledgerv1.Entry{leg(a, debit, 700), leg(cards, credit, 700)}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)

	jan31, _ := eod.ParseDate("2026-01-31")
	dying := &dyingStore{PGStore: pg}
	runCtx, kill := context.WithCancel(ctx)
	closer.after = func() { dying.dead.Store(true); kill() } // dies the moment the ledger closed the day
	if _, err := orch(dying, "orch-a").Run(runCtx, jan31); err == nil {
		t.Fatal("the run that died reported success")
	}
	kill()
	closer.after = nil
	if openDay() != "2026-02-01" {
		t.Fatalf("open day %s after the crash", openDay())
	}
	// Its lease outlives it; a second orchestrator waits for it to expire.
	if _, err := orch(pg, "orch-b").Run(ctx, jan31); !errors.Is(err, eod.ErrLeaseHeld) {
		t.Fatalf("ran under the dead process's lease: %v", err)
	}
	if _, err := c.super.Exec(ctx, `UPDATE eod.runs SET lease_until = now() - interval '1 second' WHERE business_date = '2026-01-31'`); err != nil {
		t.Fatal(err)
	}
	rep, err = orch(pg, "orch-b").Run(ctx, jan31)
	if err != nil || !rep.Complete {
		t.Fatalf("rerun 2026-01-31: %v %+v", err, rep)
	}

	// The ledger closed each day once, both seals are signed, each day's
	// accrual was posted once and the expired hold was voided.
	if openDay() != "2026-02-01" {
		t.Errorf("the rerun closed another day: open day %s", openDay())
	}
	var seals, signed, accruals, unvoided int
	if err := c.ledgerOwner.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM ledger.day_seals WHERE business_date IN ('2026-01-30', '2026-01-31')),
		       (SELECT count(*) FROM ledger.seal_signatures WHERE business_date IN ('2026-01-30', '2026-01-31')),
		       (SELECT count(*) FROM ledger.transactions WHERE code = 'profit_accrual'),
		       (SELECT count(*) FROM ledger.transactions t WHERE t.kind = 'pending'
		          AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id))`).
		Scan(&seals, &signed, &accruals, &unvoided); err != nil {
		t.Fatal(err)
	}
	if seals != 2 || signed != 2 || accruals != 2 || unvoided != 0 {
		t.Errorf("seals %d signed %d accruals %d unvoided holds %d", seals, signed, accruals, unvoided)
	}

	// January's statements, from the ledger, tie out.
	steps := map[string]eod.StepRecord{}
	for _, s := range rep.Steps {
		steps[s.Step] = s
	}
	if !strings.Contains(steps[eod.StepStatements].Outcome, "2 statements for 2026-01") {
		t.Errorf("statements outcome %q", steps[eod.StepStatements].Outcome)
	}
	for acct, closing := range map[string]int64{a: 100000 - 2500 + 89 + 89, b: 2500} {
		raw, err := os.ReadFile(filepath.Join(dir, "2026-01-"+acct+".json")) //nolint:gosec // test temp dir
		if err != nil {
			t.Fatal(err)
		}
		st, err := statements.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := statements.Verify(st); err != nil || st.ClosingBalanceMinor != closing {
			t.Errorf("statement %s: closing %d want %d, %v", acct, st.ClosingBalanceMinor, closing, err)
		}
	}

	// An operator reruns the statements step (audited); the files are
	// already there and are kept.
	if err := pg.Rerun(ctx, jan31, eod.StepStatements, "user:ops-1", "check January statements again"); err != nil {
		t.Fatal(err)
	}
	if rep, err = orch(pg, "orch-c").Run(ctx, jan31); err != nil {
		t.Fatal(err)
	}
	for _, s := range rep.Steps {
		if s.Step == eod.StepStatements && !strings.Contains(s.Outcome, "0 written, 2 already present") {
			t.Errorf("statements rerun %q", s.Outcome)
		}
	}
	if openDay() != "2026-02-01" {
		t.Errorf("open day %s", openDay())
	}
}
