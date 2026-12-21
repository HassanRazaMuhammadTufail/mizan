// Command eod runs the bank's end of day for one business date, and lets an
// operator inspect it, rerun a step or mark a step done. See
// docs/design/end-of-day.md.
//
//	eod run [-date YYYY-MM-DD|open] [-statements-dir DIR] [-skip-seal]
//	eod status -date YYYY-MM-DD
//	eod rerun -date YYYY-MM-DD -step NAME -actor user:<id> -reason TEXT
//	eod mark-done -date YYYY-MM-DD -step NAME -actor user:<id> -reason TEXT
//
// run takes the date's lease, runs the steps that are not done (resuming
// after a crash), prints the report as JSON and exits non-zero unless every
// step is done. rerun and mark-done are refused while a run holds the date;
// both are written to the eod audit log with the actor and the reason.
//
// Configuration (environment):
//
//	EOD_DATABASE_URL(_FILE)     the eod run log, a member of mizan_eod_app (required)
//	LEDGER_DATABASE_URL(_FILE)  the ledger database as a member of mizan_ledger_reader,
//	                            for the business day, holds and accounts (run only;
//	                            until the ledger has GetBusinessDay and ListAccounts)
//	LEDGER_ADDR, LEDGER_SERVER_NAME, TLS_CERT_FILE, TLS_KEY_FILE, TLS_CA_FILE
//	                            the ledger's gRPC address and this job's certificate,
//	                            named "statements", for month-end statements (run only)
//	EOD_OWNER                   this orchestrator's name in the lease, default host:pid
//
// Reconciliation (run only; all of it, or none of it). Setting
// RECON_DATABASE_URL turns it on, and then every other setting is required:
//
//	RECON_DATABASE_URL(_FILE)   recon's database, a member of mizan_recon_app
//	PAYMENTS_DATABASE_URL(_FILE) payments as a member of mizan_payments_reader
//	RECON_TLS_CERT_FILE, RECON_TLS_KEY_FILE
//	                            the "recon" certificate for the ledger (CA: TLS_CA_FILE)
//	RAIL_URL, RAIL_SERVER_NAME (default "simulators"), RAIL_TLS_CERT_FILE,
//	RAIL_TLS_KEY_FILE, RAIL_TLS_CA_FILE
//	                            the rail and Mizan's participant certificate
//	RAIL_STATEMENT_ACCOUNTS     comma-separated IBANs whose camt.053 to read
//	RAIL_SETTLEMENT_ACCOUNT_ID  the ledger id of settlement:aani:AED
//	SUSPENSE_ACCOUNT_ID         the ledger id of suspense:recon:AED (ledger migration 00005)
//	SUSPENSE_CURRENCY           default AED
//
// The reconcile step then reconciles the closed date (as `recon run`) and
// moves its breaks to suspense (as `recon suspense sync`); its outcome
// carries both. Without RECON_DATABASE_URL eod logs that reconciliation is
// off and the step reports NOT BUILT ("reconciliation not configured").
//
// The day is closed by the ledger at its own cut-off (DAY_CLOSE_CUTOFF); the
// close step waits for it, since the ledger has no RPC to close a named day.
// The product engine (P9.2) is not wired in: its step reports NOT BUILT.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

type runConfig struct {
	EODURL, LedgerURL        string
	LedgerAddr, LedgerServer string
	TLS                      mtls.Files
	Owner                    string
	Recon                    *reconConfig // nil: reconciliation is off
}

type lookupFunc func(string) (string, bool)

func loadConfig(lookup lookupFunc, readFile func(string) ([]byte, error), forRun bool) (runConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := runConfig{EODURL: l.Secret("EOD_DATABASE_URL"), Owner: l.Optional("EOD_OWNER", "")}
	if forRun {
		c.LedgerURL = l.Secret("LEDGER_DATABASE_URL")
		c.LedgerAddr = l.Required("LEDGER_ADDR")
		c.LedgerServer = l.Optional("LEDGER_SERVER_NAME", "ledger")
		c.TLS = mtls.LoadFiles(l)
		rc, err := loadReconConfig(lookup, readFile)
		c.Recon = rc
		return c, errors.Join(l.Err(), err)
	}
	return c, l.Err()
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.LookupEnv, os.ReadFile, os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "eod:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: eod run|status|rerun|mark-done ... (see the package comment)")
	}
	switch args[0] {
	case "run":
		return runDay(ctx, args[1:], lookup, readFile, stdout)
	case "status":
		return status(ctx, args[1:], lookup, readFile, stdout)
	case "rerun", "mark-done":
		return override(ctx, args[0], args[1:], lookup, readFile, stdout)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

type overrideArgs struct {
	date                time.Time
	step, actor, reason string
}

func parseOverride(cmd string, args []string) (overrideArgs, error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o overrideArgs
	var d string
	fs.StringVar(&d, "date", "", "business date, YYYY-MM-DD")
	fs.StringVar(&o.step, "step", "", "step name")
	fs.StringVar(&o.actor, "actor", "", "who: user:<staff id>")
	fs.StringVar(&o.reason, "reason", "", "why, for the audit log")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	var err error
	if o.date, err = eod.ParseDate(d); err != nil {
		return o, err
	}
	if o.step == "" || o.actor == "" || o.reason == "" {
		return o, fmt.Errorf("%s needs -date, -step, -actor and -reason", cmd)
	}
	return o, nil
}

func override(ctx context.Context, cmd string, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) error {
	o, err := parseOverride(cmd, args)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(lookup, readFile, false)
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, db.Config{DSN: cfg.EODURL, MaxConns: 2})
	if err != nil {
		return err
	}
	defer pool.Close()
	st := eod.PGStore{Pool: pool}
	if cmd == "rerun" {
		err = st.Rerun(ctx, o.date, o.step, o.actor, o.reason)
	} else {
		err = st.MarkDone(ctx, o.date, o.step, o.actor, o.reason)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s %s/%s by %s, audited\n", cmd, eod.DateString(o.date), o.step, o.actor)
	return err
}

func status(ctx context.Context, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	d := fs.String("date", "", "business date, YYYY-MM-DD")
	if err := fs.Parse(args); err != nil {
		return err
	}
	date, err := eod.ParseDate(*d)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(lookup, readFile, false)
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, db.Config{DSN: cfg.EODURL, MaxConns: 2})
	if err != nil {
		return err
	}
	defer pool.Close()
	st := eod.PGStore{Pool: pool}
	steps, err := st.Steps(ctx, date)
	if err != nil {
		return err
	}
	audits, err := st.Audit(ctx, date)
	if err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{"business_date": eod.DateString(date), "steps": steps, "overrides": audits})
}

func runDay(ctx context.Context, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	d := fs.String("date", "open", "business date, YYYY-MM-DD, or \"open\" for the ledger's open day")
	dir := fs.String("statements-dir", "./statements", "where month-end statements are written")
	skipSeal := fs.Bool("skip-seal", false, "do not wait for the day's seal to be signed (a ledger without OpenBao)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *d != "open" {
		if _, err := eod.ParseDate(*d); err != nil {
			return err
		}
	}
	cfg, err := loadConfig(lookup, readFile, true)
	if err != nil {
		return err
	}
	eodPool, err := db.Open(ctx, db.Config{DSN: cfg.EODURL, MaxConns: 4})
	if err != nil {
		return err
	}
	defer eodPool.Close()
	ledgerPool, err := db.Open(ctx, db.Config{DSN: cfg.LedgerURL, MaxConns: 2})
	if err != nil {
		return err
	}
	defer ledgerPool.Close()
	tc, err := mtls.ClientConfig(cfg.TLS, cfg.LedgerServer)
	if err != nil {
		return err
	}
	client, conn, err := statements.Dial(cfg.LedgerAddr, credentials.NewTLS(tc))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	logger := logging.New(os.Stderr, eod.Service, slog.LevelInfo)
	var rec eod.Reconciler = reconOff{}
	if cfg.Recon == nil {
		logger.WarnContext(ctx, "reconciliation is off: RECON_DATABASE_URL is not set; the reconcile step will report not configured")
	} else {
		r, closeRecon, err := openReconciler(ctx, cfg.Recon, cfg.LedgerAddr, cfg.LedgerServer, logging.New(os.Stderr, recon.Service, slog.LevelInfo))
		if err != nil {
			return err
		}
		defer closeRecon()
		rec = r
	}

	view := eod.PGLedgerView{Pool: ledgerPool}
	var date time.Time
	if *d == "open" {
		if date, err = view.OpenBusinessDate(ctx); err != nil {
			return err
		}
	} else {
		date, _ = eod.ParseDate(*d)
	}
	plan := eod.Config{Ledger: view, SkipSeal: *skipSeal, Reconciler: rec,
		Statements: &eod.StatementsJob{Generator: &statements.Generator{Ledger: client}, Dir: *dir}}
	o, err := eod.New(eod.PGStore{Pool: eodPool}, plan.Plan, eod.Options{Owner: cfg.Owner, Logger: logger})
	if err != nil {
		return err
	}
	rep, err := o.Run(ctx, date)
	if rep.Date.IsZero() {
		return err
	}
	if werr := writeJSON(stdout, rep); werr != nil && err == nil {
		err = werr
	}
	return err
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
