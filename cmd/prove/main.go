// Command prove is the proof harness (ADR-008). It drives a ledger through
// its gRPC API with concurrent transfers, retries, duplicated requests,
// aborted calls, connections cut after the ledger answered, holds, worker
// kills and SIGKILLs of a ledger process, records everything it sent and was
// told, and checks invariants I1 to I6 against its own record. With
// --controls it then runs the negative controls, which break the harness on
// purpose; each must make its invariant fail.
//
// Modes:
//
//	--embedded (default)  Postgres in a container (Docker), the ledger's gRPC
//	                      server in-process on a localhost listener behind
//	                      mutual TLS with the production policy, and the
//	                      background worker, which the harness kills and
//	                      restarts. Reads as the auditor role. With
//	                      --ledger-process (default) the ledger binary
//	                      also runs as a separate OS process on the same
//	                      database, half the workers talk to it, and it is
//	                      SIGKILLed and restarted at seeded random moments
//	                      (scenario 5); its database connections go through
//	                      a Postgres proxy in the harness that terminates
//	                      TLS and cuts some COMMITs after Postgres answered.
//	                      Scenario 4 (conn_cut) sends calls through a
//	                      one-call proxy that drops the connection after the
//	                      ledger answered and before the client sees it.
//	--target host:port    an external ledger over mutual TLS. Certificates:
//	                      TLS_CERT_FILE, TLS_KEY_FILE, TLS_CA_FILE (the
//	                      "prove" client certificate: opens accounts, reads)
//	                      and PAYMENTS_TLS_CERT_FILE, PAYMENTS_TLS_KEY_FILE
//	                      (a "payments" certificate: the database allows the
//	                      payment transaction codes to payments only).
//	                      PROVE_AUDITOR_DSN, if set, is a login in
//	                      mizan_ledger_auditor for the SQL checks and
//	                      verify_ledger(). --insecure-headers instead talks
//	                      plaintext to a ledger run with
//	                      GRPC_INSECURE_FOR_TESTS=true.
//
// Exit status: 0 when the verdict is PASS, 1 when it is FAIL, 2 when the
// harness could not run.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/prove"
)

type options struct {
	target          string
	insecureHeaders bool
	serverName      string
	seed            uint64
	workers         int
	ops             int
	duration        time.Duration
	customers       int
	fault           string
	controls        bool
	controlOps      int
	report          string
	commit          string
	repo            string
	workerKills     bool
	holdExpiryEvery time.Duration
	ledgerProcess   bool
	ledgerBin       string
	pgCutRate       float64
	gate            bool
	idleInTx        time.Duration
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func parse(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("prove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	embedded := fs.Bool("embedded", true, "run against an in-process ledger (default unless --target is set)")
	fs.StringVar(&o.target, "target", "", "host:port of an external ledger")
	fs.BoolVar(&o.insecureHeaders, "insecure-headers", false, "with --target: plaintext, identity from x-mizan-service headers (ledger in GRPC_INSECURE_FOR_TESTS mode)")
	fs.StringVar(&o.serverName, "server-name", "ledger", "with --target: the name the ledger's certificate must carry")
	fs.Uint64Var(&o.seed, "seed", 1, "random seed")
	fs.IntVar(&o.workers, "workers", 8, "concurrent clients")
	fs.IntVar(&o.ops, "ops", 1500, "scenario iterations in the main run (0: use --duration)")
	fs.DurationVar(&o.duration, "duration", 0, "how long to run when --ops is 0")
	fs.IntVar(&o.customers, "customers", 8, "customer accounts per run")
	fs.StringVar(&o.fault, "fault", prove.FaultNone, "break the harness on purpose for the main run: none, double-count-replays, skip-idempotency")
	fs.BoolVar(&o.controls, "controls", false, "after the main run, run every negative control; each must be caught")
	fs.IntVar(&o.controlOps, "control-ops", 500, "scenario iterations per negative control")
	fs.StringVar(&o.report, "report", "", "write the JSON report here")
	fs.StringVar(&o.commit, "commit", "", "git commit to record in the report")
	fs.StringVar(&o.repo, "repo", "", "repository root (default: nearest directory with go.mod)")
	fs.BoolVar(&o.workerKills, "worker-kills", true, "embedded: kill and restart the ledger worker during the run")
	fs.BoolVar(&o.ledgerProcess, "ledger-process", true, "embedded: also run the ledger binary as a separate process on the same database, SIGKILL and restart it during the run (scenario 5) and cut COMMITs between it and Postgres")
	fs.StringVar(&o.ledgerBin, "ledger-bin", "", "embedded: a prebuilt ledger binary for --ledger-process (default: build ./cmd/ledger into a temporary directory)")
	fs.Float64Var(&o.pgCutRate, "pg-commit-cut-rate", 0.03, "embedded: chance that the Postgres proxy cuts a COMMIT of the ledger process after Postgres answered it")
	fs.BoolVar(&o.gate, "gate", true, "embedded: after the ledger runs, start the customers and payments services and the rail in process and run the phase 2 and 3 gate scenarios")
	fs.DurationVar(&o.idleInTx, "idle-in-tx-timeout", 0, "embedded: set idle_in_transaction_session_timeout on the ledger's database login so Postgres ends abandoned transactions (0: off, the default; see #106)")
	fs.DurationVar(&o.holdExpiryEvery, "hold-expiry-every", 0, "the hold-expiry worker interval (embedded default 250ms; target default 5s)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if o.target != "" && *embedded && isSet(fs, "embedded") {
		return o, errors.New("--embedded and --target are exclusive")
	}
	if o.ops <= 0 && o.duration <= 0 {
		return o, errors.New("set --ops or --duration")
	}
	if o.fault != prove.FaultNone {
		if _, ok := prove.Controls[o.fault]; !ok {
			return o, fmt.Errorf("unknown --fault %q", o.fault)
		}
	}
	return o, nil
}

func isSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

func run(args []string, stdout, stderr io.Writer) int {
	o, err := parse(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintln(stderr, "prove:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rep, err := prove1(ctx, o, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "prove:", err)
		return 2
	}
	rep.Summary(stdout)
	if o.report != "" {
		if err := rep.WriteJSON(o.report); err != nil {
			_, _ = fmt.Fprintln(stderr, "prove:", err)
			return 2
		}
		_, _ = fmt.Fprintln(stdout, "report:", o.report)
	}
	if rep.Verdict != prove.Pass {
		return 1
	}
	return 0
}

func prove1(ctx context.Context, o options, stderr io.Writer) (*prove.Report, error) {
	start := time.Now()
	progress := func(s string) { _, _ = fmt.Fprintf(stderr, "%s %s\n", time.Now().Format("15:04:05.000"), s) }
	rep := &prove.Report{
		Harness: "v1", Commit: o.commit, Seed: o.seed, StartedAt: start.UTC().Format(time.RFC3339),
		Machine: fmt.Sprintf("%s/%s, %d CPUs, %s", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.Version()),
	}

	var tgt prove.Target
	var emb *prove.Embedded
	if o.target == "" {
		rep.Mode = "embedded"
		root := o.repo
		if root == "" {
			var err error
			if root, err = findRepo(); err != nil {
				return nil, err
			}
		}
		progress("starting Postgres, the ledger (mTLS) and its worker")
		// The ledger's warnings and errors go to stderr; routine call logs
		// are left out.
		log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
		e, err := prove.StartEmbedded(ctx, prove.EmbeddedOptions{
			RepoRoot: root, Log: log, HoldExpiryEvery: o.holdExpiryEvery,
			LedgerProcess: o.ledgerProcess, LedgerBin: o.ledgerBin, Seed: o.seed, PGCommitCutRate: o.pgCutRate, IdleInTxTimeout: o.idleInTx, Progress: progress,
		})
		if err != nil {
			return nil, err
		}
		defer e.Close()
		tgt, emb = e.Target, e
		rep.Images = map[string]string{"postgres": e.PostgresImage}
	} else {
		rep.Mode = "target"
		t, closeFn, err := external(ctx, o)
		if err != nil {
			return nil, err
		}
		defer closeFn()
		tgt = t
	}
	rep.Transport = tgt.Transport

	mainRun, err := prove.Run(ctx, tgt, prove.Config{
		Name: "main", Seed: o.seed, Workers: o.workers, Ops: o.ops, Duration: o.duration,
		Customers: o.customers, Fault: o.fault, WorkerKills: o.workerKills, LedgerKills: true, Progress: progress,
	})
	if err != nil {
		return nil, err
	}
	rep.Main = mainRun
	if o.fault != prove.FaultNone {
		// A broken main run is itself a control: it passes only if caught.
		// Its own verdict is FAIL by design; the report's verdict then
		// depends on whether the failure was the required one.
		rep.ControlResults = append(rep.ControlResults, prove.Control(mainRun))
	}
	if o.controls {
		for _, fault := range []string{prove.FaultDoubleCountReplays, prove.FaultSkipIdempotency} {
			c, err := prove.Run(ctx, tgt, prove.Config{
				Name: "control-" + fault, Seed: o.seed, Workers: o.workers, Ops: o.controlOps,
				Customers: o.customers, Fault: fault, WorkerKills: o.workerKills, LedgerKills: true, Progress: progress,
			})
			if err != nil {
				return nil, err
			}
			rep.Controls = append(rep.Controls, c)
			rep.ControlResults = append(rep.ControlResults, prove.Control(c))
		}
	}
	if o.gate && emb != nil {
		progress("starting the customers and payments services and the rail for the phase 2 and 3 scenarios")
		sv, err := emb.StartServices(ctx)
		if err != nil {
			return nil, err
		}
		rep.Gate = prove.RunGate(ctx, sv, progress)
	}
	rep.Duration = time.Since(start).Round(time.Millisecond).String()
	rep.Finalise(o.fault != prove.FaultNone)
	return rep, nil
}

// external connects to a ledger the harness did not start.
func external(ctx context.Context, o options) (prove.Target, func(), error) {
	var closers []func()
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	t := prove.Target{AdminService: "prove", MoneyService: "payments", HoldExpiryEvery: o.holdExpiryEvery}
	if t.HoldExpiryEvery <= 0 {
		t.HoldExpiryEvery = 5 * time.Second // worker.ExpireHolds default
	}
	dial := func(creds credentials.TransportCredentials) (*grpc.ClientConn, error) {
		cc, err := grpc.NewClient(o.target, grpc.WithTransportCredentials(creds))
		if err != nil {
			return nil, err
		}
		closers = append(closers, func() { _ = cc.Close() })
		return cc, nil
	}
	if o.insecureHeaders {
		cc, err := dial(insecure.NewCredentials())
		if err != nil {
			return t, closeAll, err
		}
		t.Admin, t.Money, t.HeaderIdentity = cc, cc, true
		t.Transport = "external ledger " + o.target + ", PLAINTEXT with x-mizan-service headers (GRPC_INSECURE_FOR_TESTS)"
	} else {
		ca := os.Getenv("TLS_CA_FILE")
		proveF := mtls.Files{Cert: os.Getenv("TLS_CERT_FILE"), Key: os.Getenv("TLS_KEY_FILE"), CA: ca}
		payF := mtls.Files{Cert: os.Getenv("PAYMENTS_TLS_CERT_FILE"), Key: os.Getenv("PAYMENTS_TLS_KEY_FILE"), CA: ca}
		for _, f := range []mtls.Files{proveF, payF} {
			if f.Cert == "" || f.Key == "" || f.CA == "" {
				return t, closeAll, errors.New("--target needs TLS_CERT_FILE, TLS_KEY_FILE, TLS_CA_FILE (prove) and PAYMENTS_TLS_CERT_FILE, PAYMENTS_TLS_KEY_FILE (payments), or --insecure-headers")
			}
		}
		for i, f := range []mtls.Files{proveF, payF} {
			cfg, err := mtls.ClientConfig(f, o.serverName)
			if err != nil {
				return t, closeAll, err
			}
			cc, err := dial(credentials.NewTLS(cfg))
			if err != nil {
				return t, closeAll, err
			}
			if i == 0 {
				t.Admin = cc
			} else {
				t.Money = cc
			}
		}
		t.Transport = "external ledger " + o.target + ", mutual TLS as prove (accounts, reads) and payments (money)"
	}
	if dsn := os.Getenv("PROVE_AUDITOR_DSN"); dsn != "" {
		pool, err := db.Open(ctx, db.Config{DSN: dsn})
		if err != nil {
			return t, closeAll, fmt.Errorf("auditor connection: %w", err)
		}
		closers = append(closers, pool.Close)
		t.Auditor = pool
	}
	if _, _, err := net.SplitHostPort(o.target); err != nil {
		return t, closeAll, fmt.Errorf("--target: %w", err)
	}
	return t, closeAll, nil
}

func findRepo() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "migrations", "ledger")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir || strings.TrimSpace(parent) == "" {
			return "", errors.New("cannot find the repository root; pass --repo")
		}
		dir = parent
	}
}
