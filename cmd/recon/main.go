// Command recon reconciles Mizan's rail position for one closed business
// date, and lets staff explain or resolve what it finds. See
// docs/design/reconciliation.md.
//
//	recon run -date YYYY-MM-DD
//	recon show -date YYYY-MM-DD
//	recon explain|resolve|reopen -id <break id> -actor user:<id> -reason TEXT
//	recon suspense propose -break <break id> -actor user:<id>
//	recon suspense approve|reject -id <item id> -actor user:<id> -reason TEXT
//	recon suspense clear -break <break id> -actor user:<id>
//	recon suspense sync -date YYYY-MM-DD
//	recon suspense list [-all]
//	recon suspense ageing [-as-of YYYY-MM-DD] [-flag-after DAYS]
//
// run reads the rail's camt.053 statements, the payments records (over the
// payments API) and the ledger's settlement account for the date, stores the report (unless the
// latest one for the date is identical) and prints it as JSON. Breaks are a
// result: run exits 0 with breaks, non-zero only if it could not reconcile.
// show prints the latest report and the date's breaks with their status.
// explain, resolve and reopen move one break and write the audit log.
//
// suspense moves breaks' money differences to the suspense account under
// maker-checker (docs/design/reconciliation.md, "Breaks to suspense"):
// propose (the reconciler proposes by itself in sync), approve or reject by a
// different staff user (approve posts to the ledger), clear (reverse the
// posting of a resolved or cleared break; sync does it too), sync (what
// eod's reconcile step runs after a date), list and ageing (live items by
// age; older than -flag-after days, default 7, are flagged).
//
// Configuration (environment):
//
//	RECON_DATABASE_URL(_FILE)     recon's database, a member of mizan_recon_app (required)
//	LEDGER_ADDR, LEDGER_SERVER_NAME (default "ledger"), TLS_CERT_FILE, TLS_KEY_FILE,
//	TLS_CA_FILE                   the ledger and this job's certificate, named "recon" (run only)
//	PAYMENTS_ADDR, PAYMENTS_SERVER_NAME (default "payments")
//	                              the payments API, called with the same "recon" certificate
//	                              (ListPaymentsForReconciliation only; run only). Recon has
//	                              no payments database login: PAYMENTS_DATABASE_URL(_FILE),
//	                              which older versions read, is refused if set.
//	RAIL_URL, RAIL_SERVER_NAME (default "simulators"), RAIL_TLS_CERT_FILE,
//	RAIL_TLS_KEY_FILE, RAIL_TLS_CA_FILE
//	                              the rail and the certificate to read it with (run only):
//	                              the read-only "recon" one, or Mizan's participant certificate
//	RAIL_STATEMENT_ACCOUNTS       optional, comma-separated IBANs whose camt.053 to read one
//	                              by one (run only). Unset (the default): read the rail's
//	                              participant-wide camt.053, which covers every account
//	                              Mizan holds there, and needs only the rail's read-only
//	                              statement certificate (the "recon" one).
//	RAIL_STATEMENT_CURRENCY       currency of the participant-wide statement, default AED
//	RAIL_SETTLEMENT_ACCOUNT_ID    the ledger id of settlement:aani:AED (run, suspense)
//	SUSPENSE_ACCOUNT_ID           the ledger id of the suspense account (suspense)
//	SUSPENSE_CURRENCY             the currency of both accounts, default AED (suspense)
//	TRACING_ENDPOINT              OTLP/gRPC collector host:port; empty (default) = tracing
//	                              off (run, and suspense approve, clear and sync: the
//	                              commands that call other services), see
//	                              docs/design/tracing.md
//
// suspense approve, clear and sync also need the LEDGER_* and TLS_* settings
// (the "recon" certificate, allowed Post and Reverse with recon_suspense).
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
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

type lookupFunc func(string) (string, bool)

type runConfig struct {
	ReconURL                     string
	LedgerAddr, LedgerServer     string
	PaymentsAddr, PaymentsServer string
	LedgerTLS                    mtls.Files
	RailURL, RailServer          string
	RailTLS                      mtls.Files
	Accounts                     []string
	StatementCurrency            string
	SettlementAccountID          string
	Tracing                      otel.Config // off unless TRACING_ENDPOINT is set (docs/design/tracing.md)
}

func loadConfig(lookup lookupFunc, readFile func(string) ([]byte, error), forRun bool) (runConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := runConfig{ReconURL: l.Secret("RECON_DATABASE_URL")}
	if !forRun {
		return c, l.Err()
	}
	c.PaymentsAddr = l.Required("PAYMENTS_ADDR")
	c.PaymentsServer = l.Optional("PAYMENTS_SERVER_NAME", "payments")
	c.LedgerAddr = l.Required("LEDGER_ADDR")
	c.LedgerServer = l.Optional("LEDGER_SERVER_NAME", "ledger")
	c.LedgerTLS = mtls.LoadFiles(l)
	c.RailURL = l.Required("RAIL_URL")
	c.RailServer = l.Optional("RAIL_SERVER_NAME", "simulators")
	c.RailTLS = mtls.Files{Cert: l.Required("RAIL_TLS_CERT_FILE"), Key: l.Required("RAIL_TLS_KEY_FILE"), CA: l.Required("RAIL_TLS_CA_FILE")}
	c.SettlementAccountID = l.Required("RAIL_SETTLEMENT_ACCOUNT_ID")
	accts := l.Optional("RAIL_STATEMENT_ACCOUNTS", "")
	c.StatementCurrency = l.Optional("RAIL_STATEMENT_CURRENCY", "AED")
	var errs []error
	tc, err := otel.LoadConfig(l)
	if err != nil {
		errs = append(errs, err)
	}
	c.Tracing = tc
	if err := l.Err(); err != nil {
		errs = append(errs, err)
	}
	for _, k := range []string{"PAYMENTS_DATABASE_URL", "PAYMENTS_DATABASE_URL_FILE"} {
		if _, set := lookup(k); set {
			errs = append(errs, errors.New(k+": recon no longer reads the payments database; unset it and set PAYMENTS_ADDR"))
		}
	}
	for _, a := range strings.Split(accts, ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		i, err := iban.Parse(a)
		if err != nil {
			// Never echo the value: it is an account number.
			errs = append(errs, errors.New("RAIL_STATEMENT_ACCOUNTS: an entry is not a valid IBAN"))
			continue
		}
		c.Accounts = append(c.Accounts, i.Electronic())
	}
	if c.SettlementAccountID != "" {
		if _, err := uuid.Parse(c.SettlementAccountID); err != nil {
			errs = append(errs, errors.New("RAIL_SETTLEMENT_ACCOUNT_ID: not a uuid"))
		}
	}
	return c, errors.Join(errs...)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.LookupEnv, os.ReadFile, os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "recon:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: recon run|show|explain|resolve|reopen ... (see the package comment)")
	}
	switch args[0] {
	case "run":
		return runDate(ctx, args[1:], lookup, readFile, stdout)
	case "show":
		return show(ctx, args[1:], lookup, readFile, stdout)
	case "explain", "resolve", "reopen":
		return setStatus(ctx, args[0], args[1:], lookup, readFile, stdout)
	case "suspense":
		return suspenseCmd(ctx, args[1:], lookup, readFile, stdout)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func parseDate(cmd string, args []string) (time.Time, error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	d := fs.String("date", "", "business date, YYYY-MM-DD")
	if err := fs.Parse(args); err != nil {
		return time.Time{}, err
	}
	t, err := time.Parse(time.DateOnly, *d)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s: -date %q, want YYYY-MM-DD", cmd, *d)
	}
	return t, nil
}

type statusArgs struct{ id, to, actor, reason string }

func parseStatus(cmd string, args []string) (statusArgs, error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var s statusArgs
	fs.StringVar(&s.id, "id", "", "break id")
	fs.StringVar(&s.actor, "actor", "", "who: user:<staff id>")
	fs.StringVar(&s.reason, "reason", "", "why, for the audit log; no personal data")
	if err := fs.Parse(args); err != nil {
		return s, err
	}
	if s.id == "" || s.actor == "" || s.reason == "" {
		return s, fmt.Errorf("%s needs -id, -actor and -reason", cmd)
	}
	s.to = map[string]string{"explain": recon.StatusExplained, "resolve": recon.StatusResolved, "reopen": recon.StatusOpen}[cmd]
	return s, nil
}

func setStatus(ctx context.Context, cmd string, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) error {
	s, err := parseStatus(cmd, args)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(lookup, readFile, false)
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, db.Config{DSN: cfg.ReconURL, MaxConns: 2})
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := (recon.PGStore{Pool: pool}).SetStatus(ctx, s.id, s.to, s.actor, s.reason); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "break %s %s by %s, audited\n", s.id, s.to, s.actor)
	return err
}

func show(ctx context.Context, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) error {
	d, err := parseDate("show", args)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(lookup, readFile, false)
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, db.Config{DSN: cfg.ReconURL, MaxConns: 2})
	if err != nil {
		return err
	}
	defer pool.Close()
	st := recon.PGStore{Pool: pool}
	rep, v, err := st.Latest(ctx, d)
	if err != nil {
		return err
	}
	breaks, err := st.Breaks(ctx, d)
	if err != nil {
		return err
	}
	out := map[string]any{"business_date": d.Format(time.DateOnly), "report_version": v, "breaks": breaks}
	if rep != nil {
		out["report"] = json.RawMessage(rep)
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// flush sends the last spans before a one-shot command exits.
func flush(ctx context.Context, tracing *otel.Provider) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tracing.Shutdown(sctx)
}

func runDate(ctx context.Context, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) (err error) {
	d, err := parseDate("run", args)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(lookup, readFile, true)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, recon.Service, cfg.Tracing, cfg.LedgerTLS)
	if err != nil {
		return err
	}
	defer flush(ctx, tracing) // runs after the root span has ended
	ctx, end := otel.StartJob(ctx, tracing, "recon.run")
	defer func() { end(err) }()
	reconPool, err := db.Open(ctx, db.Config{DSN: cfg.ReconURL, MaxConns: 2})
	if err != nil {
		return err
	}
	defer reconPool.Close()
	conns, err := recon.Dial(recon.Endpoints{LedgerAddr: cfg.LedgerAddr, LedgerServer: cfg.LedgerServer,
		PaymentsAddr: cfg.PaymentsAddr, PaymentsServer: cfg.PaymentsServer, TLS: cfg.LedgerTLS,
		RailServer: cfg.RailServer, RailTLS: cfg.RailTLS}, tracing)
	if err != nil {
		return err
	}
	defer conns.Close()
	r := &recon.Reconciler{
		Rail:                recon.RailStatements{BaseURL: cfg.RailURL, Client: conns.Rail, Accounts: cfg.Accounts, Currency: cfg.StatementCurrency},
		Ledger:              recon.GRPCLedger{Client: conns.Ledger, SettlementAccountID: cfg.SettlementAccountID},
		Payments:            recon.GRPCPayments{Client: conns.Payments},
		Store:               recon.PGStore{Pool: reconPool},
		SettlementAccountID: cfg.SettlementAccountID,
		Logger:              logging.WithTrace(logging.New(os.Stderr, recon.Service, slog.LevelInfo)),
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	res, err := r.Run(cctx, d)
	if err != nil {
		return err
	}
	_, err = stdout.Write(res.JSON)
	return err
}
