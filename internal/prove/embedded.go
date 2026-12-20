package prove

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/worker"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
)

// EmbeddedOptions configures StartEmbedded.
type EmbeddedOptions struct {
	// RepoRoot holds deploy/postgres/init and migrations/ledger.
	RepoRoot string
	// Log receives the ledger's own logs (warnings and errors).
	Log *slog.Logger
	// HoldExpiryEvery and DeltasEvery are the worker intervals.
	HoldExpiryEvery time.Duration
	DeltasEvery     time.Duration
}

// Embedded is a whole ledger in this process: Postgres in a container,
// migrated the way every environment is; the ledger's gRPC server on a real
// localhost listener behind mutual TLS with the production policy and
// certificate identity; and the background worker. The harness reaches it
// only through gRPC clients and the auditor role.
type Embedded struct {
	Target        Target
	PostgresImage string
	closers       []func()
}

// Close stops everything StartEmbedded started, in reverse order.
func (e *Embedded) Close() {
	for i := len(e.closers) - 1; i >= 0; i-- {
		e.closers[i]()
	}
	e.closers = nil
}

func randomSecret() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// StartEmbedded starts the ledger. Close it when done, also on error (it
// is then already closed).
func StartEmbedded(ctx context.Context, o EmbeddedOptions) (_ *Embedded, err error) {
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	e := &Embedded{PostgresImage: ledgertest.Image}
	defer func() {
		if err != nil {
			e.Close()
		}
	}()

	pw, err := randomSecret()
	if err != nil {
		return nil, err
	}
	// The same pinned image and bootstrap as ledgertest and compose.
	ctr, err := tcpostgres.Run(ctx, ledgertest.Image,
		tcpostgres.WithUsername("prove"),
		tcpostgres.WithPassword(pw),
		// WithWaitStrategy replaces BasicWaitStrategies, so wait for both: the
		// second "ready" line (the first comes from the temporary init server,
		// which would answer 57P03) and the port.
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithDeadline(90*time.Second)),
	)
	if err != nil {
		return nil, fmt.Errorf("prove: start postgres (is Docker reachable?): %w", err)
	}
	e.closers = append(e.closers, func() { _ = testcontainers.TerminateContainer(ctr) })

	initDir := filepath.Join(o.RepoRoot, "deploy", "postgres", "init")
	for _, f := range []string{"01-databases.sql", "02-ledger-roles.sql"} {
		if err := ctr.CopyFileToContainer(ctx, filepath.Join(initDir, f), "/tmp/"+f, 0o644); err != nil {
			return nil, err
		}
		code, out, err := ctr.Exec(ctx, []string{"psql", "-U", "prove", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-q", "-f", "/tmp/" + f})
		if err != nil {
			return nil, fmt.Errorf("prove: bootstrap %s: %w", f, err)
		}
		if code != 0 {
			b, _ := io.ReadAll(out)
			return nil, fmt.Errorf("prove: bootstrap %s: psql exited %d: %s", f, code, b)
		}
	}

	super, err := ctr.ConnectionString(ctx, "sslmode=disable", "dbname=postgres")
	if err != nil {
		return nil, err
	}
	sconn, err := pgx.Connect(ctx, super)
	if err != nil {
		return nil, err
	}
	// Logins for this run: the migration role, a member of the app group
	// for the ledger, and a member of the auditor group for the harness.
	for _, q := range []string{
		`SELECT format('ALTER ROLE mizan_ledger_migrate PASSWORD %L', $1::text)`,
		`SELECT format('CREATE ROLE prove_ledger LOGIN PASSWORD %L IN ROLE mizan_ledger_app', $1::text)`,
		`SELECT format('CREATE ROLE prove_auditor LOGIN PASSWORD %L IN ROLE mizan_ledger_auditor', $1::text)`,
	} {
		var stmt string
		if err := sconn.QueryRow(ctx, q, pw).Scan(&stmt); err != nil {
			_ = sconn.Close(ctx)
			return nil, err
		}
		if _, err := sconn.Exec(ctx, stmt); err != nil {
			_ = sconn.Close(ctx)
			return nil, err
		}
	}
	_ = sconn.Close(ctx)

	host, err := ctr.Host(ctx)
	if err != nil {
		return nil, err
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return nil, err
	}
	dsn := func(user string) string {
		return fmt.Sprintf("postgres://%s:%s@%s:%s/ledger?sslmode=disable", user, pw, host, port.Port())
	}

	mdb, err := sql.Open("pgx", dsn("mizan_ledger_migrate"))
	if err != nil {
		return nil, err
	}
	prov, err := goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join(o.RepoRoot, "migrations", "ledger")))
	if err == nil {
		_, err = prov.Up(ctx)
	}
	_ = mdb.Close()
	if err != nil {
		return nil, fmt.Errorf("prove: migrate: %w", err)
	}

	app, err := db.Open(ctx, db.Config{DSN: dsn("prove_ledger"), AllowInsecureForTests: true})
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, app.Close)
	auditor, err := db.Open(ctx, db.Config{DSN: dsn("prove_auditor"), AllowInsecureForTests: true})
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, auditor.Close)

	// Certificates: a throwaway CA, the ledger's server certificate, and
	// two client certificates: "prove" (opens accounts, reads; the policy
	// allows it every RPC) and "payments" (moves money: the database allows
	// the payment transaction codes to payments only).
	certDir, err := os.MkdirTemp("", "mizan-prove-certs-")
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, func() { _ = os.RemoveAll(certDir) })
	var serverF, proveF, paymentsF mtls.Files
	if err := withCertTB(certDir, func(tb testing.TB) {
		ca := mtlstest.NewCA(tb, "mizan-prove-ca")
		serverF, proveF, paymentsF = ca.Issue("ledger"), ca.Issue("prove"), ca.Issue("payments")
	}); err != nil {
		return nil, err
	}
	scfg, err := mtls.ServerConfig(serverF)
	if err != nil {
		return nil, err
	}

	svc := service.New(store.New(app), service.CertIdentity{}, o.Log)
	srv := service.NewGRPCServer(svc, service.ServerOptions{
		Credentials: credentials.NewTLS(scfg),
		Policy:      service.LedgerPolicy(),
		Caller:      service.CertService,
		Logger:      o.Log,
	})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = srv.Serve(ln) }()
	e.closers = append(e.closers, func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(sctx)
		<-served
	})

	dial := func(f mtls.Files) (*grpc.ClientConn, error) {
		ccfg, err := mtls.ClientConfig(f, "localhost")
		if err != nil {
			return nil, err
		}
		cc, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(ccfg)))
		if err != nil {
			return nil, err
		}
		e.closers = append(e.closers, func() { _ = cc.Close() })
		return cc, nil
	}
	adminConn, err := dial(proveF)
	if err != nil {
		return nil, err
	}
	moneyConn, err := dial(paymentsF)
	if err != nil {
		return nil, err
	}

	if o.HoldExpiryEvery <= 0 {
		o.HoldExpiryEvery = 250 * time.Millisecond
	}
	if o.DeltasEvery <= 0 {
		o.DeltasEvery = 200 * time.Millisecond
	}
	runner, err := worker.NewRunner(app, worker.Options{Logger: o.Log},
		worker.ExpireHolds{Every: o.HoldExpiryEvery}, worker.ApplyBalanceDeltas{Every: o.DeltasEvery})
	if err != nil {
		return nil, err
	}
	wc := &workerCtl{r: runner}
	wc.Start()
	e.closers = append(e.closers, wc.Stop)

	e.Target = Target{
		Admin: adminConn, Money: moneyConn,
		AdminService: "prove", MoneyService: "payments",
		Auditor: auditor, Worker: wc, HoldExpiryEvery: o.HoldExpiryEvery,
		Transport: "embedded ledger over gRPC on " + ln.Addr().String() +
			", mutual TLS 1.3 (throwaway CA), LedgerPolicy, CertIdentity; client certs prove (accounts, reads) and payments (money)",
	}
	return e, nil
}

// workerCtl runs the ledger worker and can kill and restart it.
type workerCtl struct {
	r      *worker.Runner
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// Start runs the worker unless it is running.
func (w *workerCtl) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.r.Run(ctx) }()
	w.cancel, w.done = cancel, done
}

// Stop kills the worker: with no grace, a tick in flight is abandoned and
// its transaction rolls back.
func (w *workerCtl) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel == nil {
		return
	}
	w.cancel()
	<-w.done
	w.cancel, w.done = nil, nil
}

// MidTick counts ticks that ended in error; with no grace a kill during a
// tick is one.
func (w *workerCtl) MidTick() int64 {
	m := w.r.Metrics()
	return m.Get("hold-expiry", "errors") + m.Get("balance-deltas", "errors")
}

// certTB lets mtlstest, which reports through testing.TB, run outside a
// test. Only the methods mtlstest calls are implemented; Fatal becomes an
// error returned by withCertTB.
type certTB struct {
	testing.TB
	dir string
}

type tbFatal struct{ msg string }

func (t *certTB) Helper()           {}
func (t *certTB) TempDir() string   { return t.dir }
func (t *certTB) Fatal(args ...any) { panic(tbFatal{fmt.Sprint(args...)}) }
func (t *certTB) Fatalf(format string, args ...any) {
	panic(tbFatal{fmt.Sprintf(format, args...)})
}

func withCertTB(dir string, fn func(testing.TB)) (err error) {
	defer func() {
		if p := recover(); p != nil {
			f, ok := p.(tbFatal)
			if !ok {
				panic(p)
			}
			err = errors.New("prove: certificates: " + f.msg)
		}
	}()
	fn(&certTB{dir: dir})
	return nil
}
