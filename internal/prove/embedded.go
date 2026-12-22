package prove

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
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
	// LedgerProcess also runs the ledger binary as a separate OS process on
	// the same database, behind the Postgres fault proxy, for scenario 5
	// (killed with SIGKILL and restarted) and the COMMIT cut on the
	// ledger-to-Postgres hop.
	LedgerProcess bool
	// LedgerBin is a prebuilt ledger binary; empty builds ./cmd/ledger
	// into a temporary directory.
	LedgerBin string
	// Seed drives the Postgres proxy's random COMMIT cuts.
	Seed uint64
	// PGCommitCutRate is the chance that the Postgres proxy cuts a COMMIT.
	PGCommitCutRate float64
	// IdleInTxTimeout, if positive, sets idle_in_transaction_session_timeout
	// on the ledger's login role, so Postgres ends a transaction its client
	// abandoned (#106). Zero leaves the server default (off).
	IdleInTxTimeout time.Duration
	// Progress, if set, receives start-up steps.
	Progress func(string)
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

	// What StartServices needs to add the customers and payments services
	// to the same Postgres and CA.
	ctr        *tcpostgres.PostgresContainer
	pgPassword string
	pgHostPort string
	repoRoot   string
	ledgerAddr string
	certs      map[string]mtls.Files
	log        *slog.Logger

	// sealOnClose signs day seals in CloseBusinessDay (gate_p8_env.go).
	sealOnClose atomic.Pointer[service.SealFunc]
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
	e := &Embedded{PostgresImage: ledgertest.Image, repoRoot: o.RepoRoot, log: o.Log}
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
		// Every pool of every service stays open to the end of the run, and
		// each may grow to the machine's CPU count: 100 was not enough.
		testcontainers.WithCmdArgs("-c", "max_connections=200"),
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
	e.ctr, e.pgPassword = ctr, pw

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
	if o.IdleInTxTimeout > 0 {
		// A role setting applies to every new session of the ledger login,
		// the in-process pool and the ledger process alike.
		q := fmt.Sprintf("ALTER ROLE prove_ledger SET idle_in_transaction_session_timeout = %d", o.IdleInTxTimeout.Milliseconds())
		if _, err := sconn.Exec(ctx, q); err != nil {
			_ = sconn.Close(ctx)
			return nil, err
		}
	}
	_ = sconn.Close(ctx)

	// Stall watch: as the superuser, log sessions that sit idle in a
	// transaction or wait on a lock for more than a second, so a stall in
	// a run can be traced to who held what.
	wctx, stopWatch := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	go func() { defer close(watchDone); watchStalls(wctx, super, o.Log) }()
	e.closers = append(e.closers, func() { stopWatch(); <-watchDone })

	host, err := ctr.Host(ctx)
	if err != nil {
		return nil, err
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return nil, err
	}
	dsn := func(user string) string {
		return fmt.Sprintf("postgres://%s:%s@%s:%s/ledger?sslmode=disable&application_name=%s", user, pw, host, port.Port(), user)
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
	var serverF, proveF, paymentsF, pgF mtls.Files
	e.certs = map[string]mtls.Files{}
	if err := withCertTB(certDir, func(tb testing.TB) {
		ca := mtlstest.NewCA(tb, "mizan-prove-ca")
		serverF, proveF, paymentsF, pgF = ca.Issue("ledger"), ca.Issue("prove"), ca.Issue("payments"), ca.Issue("postgres")
		// For the phase 2 and 3 scenarios (StartServices): the services'
		// own certificates and their callers'.
		for _, n := range serviceCertNames {
			e.certs[n] = ca.Issue(n)
		}
		e.certs["payments"] = paymentsF
		e.certs["prove"] = proveF
	}); err != nil {
		return nil, err
	}
	scfg, err := mtls.ServerConfig(serverF)
	if err != nil {
		return nil, err
	}

	svc := service.New(store.New(app), service.CertIdentity{}, o.Log)
	svc.SetSealer(e.signSealsOnClose)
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

	payCfg, err := mtls.ClientConfig(paymentsF, "localhost")
	if err != nil {
		return nil, err
	}
	ledgerAddr := ln.Addr().String()
	e.ledgerAddr = ledgerAddr
	e.pgHostPort = net.JoinHostPort(host, port.Port())
	e.Target = Target{
		Admin: adminConn, Money: moneyConn,
		AdminService: "prove", MoneyService: "payments",
		Auditor: auditor, Worker: wc, HoldExpiryEvery: o.HoldExpiryEvery,
		Transport: "embedded ledger over gRPC on " + ledgerAddr +
			", mutual TLS 1.3 (throwaway CA), LedgerPolicy, CertIdentity; client certs prove (accounts, reads) and payments (money)",
		Cutter: func(ctx context.Context) (*CutCall, error) {
			return openCutCall(ctx, ledgerAddr, credentials.NewTLS(payCfg.Clone()))
		},
	}

	if o.LedgerProcess {
		proc, err := startLedgerProcess(ctx, o, e, procFiles{server: serverF, prove: proveF, payments: paymentsF, pg: pgF},
			net.JoinHostPort(host, port.Port()), pw)
		if err != nil {
			return nil, err
		}
		e.Target.Proc = proc
		e.Target.Transport += "; plus the ledger binary as a separate process on " + proc.Addr +
			" (same database, reached through the harness's Postgres proxy, which terminates TLS for sslmode=verify-full), SIGKILLed and restarted during the run"
	}
	return e, nil
}

type procFiles struct{ server, prove, payments, pg mtls.Files }

// startLedgerProcess builds (unless given) and starts the ledger binary,
// with its database connection through the Postgres fault proxy.
func startLedgerProcess(ctx context.Context, o EmbeddedOptions, e *Embedded, f procFiles, pgAddr, pw string) (*ProcLedger, error) {
	progress := func(s string) {
		if o.Progress != nil {
			o.Progress(s)
		}
	}
	dir, err := os.MkdirTemp("", "mizan-prove-ledger-")
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, func() { _ = os.RemoveAll(dir) })
	bin := o.LedgerBin
	if bin == "" {
		progress("building ./cmd/ledger for the ledger process")
		if bin, err = BuildLedger(ctx, o.RepoRoot, dir); err != nil {
			return nil, err
		}
	}

	pgCert, err := tls.LoadX509KeyPair(f.pg.Cert, f.pg.Key)
	if err != nil {
		return nil, err
	}
	pgp, err := newPGProxy(pgAddr, &tls.Config{Certificates: []tls.Certificate{pgCert}, MinVersion: tls.VersionTLS12}, o.Seed, o.PGCommitCutRate)
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, pgp.Close)

	// The ports are picked free and then released, so something else can take
	// one before the ledger binds it (more likely on a shared host network).
	// A bind failure picks new ports and tries again.
	var grpcAddr string
	var lp *ledgerProc
	for attempt := 1; ; attempt++ {
		var httpAddr string
		if grpcAddr, err = freePort(); err != nil {
			return nil, err
		}
		if httpAddr, err = freePort(); err != nil {
			return nil, err
		}
		// The production DSN rule: sslmode=verify-full against the run's CA.
		// The certificate the proxy presents names 127.0.0.1.
		dsn := fmt.Sprintf("postgres://prove_ledger:%s@127.0.0.1:%d/ledger?sslmode=verify-full&application_name=ledger_process&sslrootcert=%s",
			pw, pgp.Addr().Port, f.pg.CA)
		lp = &ledgerProc{
			bin: bin, grpcAddr: grpcAddr, httpAddr: httpAddr, logPath: filepath.Join(dir, "ledger.log"),
			env: []string{
				"MIZAN_SERVICE=ledger",
				"DATABASE_URL=" + dsn,
				"GRPC_ADDR=" + grpcAddr,
				"HTTP_ADDR=" + httpAddr,
				"TLS_CERT_FILE=" + f.server.Cert,
				"TLS_KEY_FILE=" + f.server.Key,
				"TLS_CA_FILE=" + f.server.CA,
				"LOG_LEVEL=error",
				"SHUTDOWN_TIMEOUT=2s",
				"HOME=" + dir,
			},
		}
		progress("starting the ledger process on " + grpcAddr)
		err = lp.Start(ctx)
		if err == nil {
			break
		}
		lp.Close()
		if attempt == 5 || !strings.Contains(err.Error(), "address already in use") {
			return nil, err
		}
	}
	e.closers = append(e.closers, lp.Close)

	dial := func(files mtls.Files) (*grpc.ClientConn, error) {
		ccfg, err := mtls.ClientConfig(files, "localhost")
		if err != nil {
			return nil, err
		}
		// Reconnect quickly after a kill: the default backoff waits a
		// second or more.
		cc, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(credentials.NewTLS(ccfg)),
			grpc.WithConnectParams(grpc.ConnectParams{
				Backoff:           backoff.Config{BaseDelay: 20 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 300 * time.Millisecond},
				MinConnectTimeout: 2 * time.Second,
			}))
		if err != nil {
			return nil, err
		}
		e.closers = append(e.closers, func() { _ = cc.Close() })
		return cc, nil
	}
	admin, err := dial(f.prove)
	if err != nil {
		return nil, err
	}
	money, err := dial(f.payments)
	if err != nil {
		return nil, err
	}
	return &ProcLedger{Admin: admin, Money: money, Control: lp, Addr: grpcAddr, PGStats: pgp.Stats, PGProxy: pgp}, nil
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

// watchStalls polls pg_stat_activity and logs long lock waits and long idle
// transactions in the ledger database, once per session and state.
func watchStalls(ctx context.Context, dsn string, log *slog.Logger) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	seen := map[string]bool{}
	for sleepCtx(ctx, 250*time.Millisecond) {
		rows, err := conn.Query(ctx, `
			SELECT pid, application_name, state, coalesce(wait_event_type, ''), coalesce(wait_event, ''),
			       extract(epoch FROM now() - coalesce(xact_start, now()))::float8,
			       coalesce(extract(epoch FROM now() - state_change), 0)::float8,
			       coalesce(pg_blocking_pids(pid)::text, ''), left(query, 80)
			FROM pg_stat_activity
			WHERE datname = 'ledger' AND pid <> pg_backend_pid()
			  AND ((state = 'idle in transaction' AND now() - state_change > interval '1 second')
			    OR (wait_event_type = 'Lock' AND now() - state_change > interval '1 second'))`)
		if err != nil {
			continue
		}
		for rows.Next() {
			var pid int
			var app, state, wtype, wevent, blockers, query string
			var xact, since float64
			if rows.Scan(&pid, &app, &state, &wtype, &wevent, &xact, &since, &blockers, &query) != nil {
				continue
			}
			k := fmt.Sprintf("%d/%s/%s", pid, state, query)
			if seen[k] {
				continue
			}
			seen[k] = true
			log.Warn("prove: postgres session stalled", "pid", pid, "app", app, "state", state, "wait", wtype+"/"+wevent,
				"xact_s", fmt.Sprintf("%.1f", xact), "in_state_s", fmt.Sprintf("%.1f", since), "blocked_by", blockers, "query", query)
		}
		rows.Close()
	}
}
