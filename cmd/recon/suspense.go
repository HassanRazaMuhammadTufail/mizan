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
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

type suspenseConfig struct {
	ReconURL                 string
	LedgerAddr, LedgerServer string
	LedgerTLS                mtls.Files
	SettlementAccountID      string
	SuspenseAccountID        string
	Currency                 string
	Tracing                  otel.Config
}

var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

func loadSuspenseConfig(lookup lookupFunc, readFile func(string) ([]byte, error), needLedger bool) (suspenseConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := suspenseConfig{ReconURL: l.Secret("RECON_DATABASE_URL"),
		SettlementAccountID: l.Required("RAIL_SETTLEMENT_ACCOUNT_ID"), SuspenseAccountID: l.Required("SUSPENSE_ACCOUNT_ID"),
		Currency: l.Optional("SUSPENSE_CURRENCY", "AED")}
	if needLedger {
		c.LedgerAddr = l.Required("LEDGER_ADDR")
		c.LedgerServer = l.Optional("LEDGER_SERVER_NAME", "ledger")
		c.LedgerTLS = mtls.LoadFiles(l)
	}
	var errs []error
	if needLedger {
		tc, err := otel.LoadConfig(l)
		if err != nil {
			errs = append(errs, err)
		}
		c.Tracing = tc
	}
	if err := l.Err(); err != nil {
		errs = append(errs, err)
	}
	for name, v := range map[string]string{"RAIL_SETTLEMENT_ACCOUNT_ID": c.SettlementAccountID, "SUSPENSE_ACCOUNT_ID": c.SuspenseAccountID} {
		if _, err := uuid.Parse(v); v != "" && err != nil {
			errs = append(errs, errors.New(name+": not a uuid"))
		}
	}
	if c.SuspenseAccountID != "" && c.SuspenseAccountID == c.SettlementAccountID {
		errs = append(errs, errors.New("SUSPENSE_ACCOUNT_ID: must differ from RAIL_SETTLEMENT_ACCOUNT_ID"))
	}
	if !currencyRE.MatchString(c.Currency) {
		errs = append(errs, errors.New("SUSPENSE_CURRENCY: want an ISO 4217 code"))
	}
	return c, errors.Join(errs...)
}

type suspenseArgs struct {
	sub, id, breakID, actor, reason string
	date, asOf                      time.Time
	all                             bool
	flagAfter                       int
}

func parseSuspense(args []string, now time.Time) (suspenseArgs, error) {
	if len(args) == 0 {
		return suspenseArgs{}, errors.New("usage: recon suspense propose|approve|reject|clear|sync|list|ageing (see the package comment)")
	}
	a := suspenseArgs{sub: args[0]}
	fs := flag.NewFlagSet("suspense "+a.sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var date, asOf string
	switch a.sub {
	case "propose", "clear":
		fs.StringVar(&a.breakID, "break", "", "break id")
		fs.StringVar(&a.actor, "actor", "", "who: user:<staff id>")
	case "approve", "reject":
		fs.StringVar(&a.id, "id", "", "suspense item id")
		fs.StringVar(&a.actor, "actor", "", "who: user:<staff id>, not the proposer")
		fs.StringVar(&a.reason, "reason", "", "why, for the audit log; no personal data")
	case "sync":
		fs.StringVar(&date, "date", "", "business date, YYYY-MM-DD")
	case "list":
		fs.BoolVar(&a.all, "all", false, "also rejected, withdrawn and cleared items")
	case "ageing":
		fs.StringVar(&asOf, "as-of", now.UTC().Format(time.DateOnly), "age as of, YYYY-MM-DD")
		fs.IntVar(&a.flagAfter, "flag-after", 7, "flag items older than this many days")
	default:
		return a, fmt.Errorf("unknown suspense command %q", a.sub)
	}
	if err := fs.Parse(args[1:]); err != nil {
		return a, err
	}
	var err error
	switch a.sub {
	case "propose", "clear":
		if a.breakID == "" || a.actor == "" {
			err = fmt.Errorf("suspense %s needs -break and -actor", a.sub)
		}
	case "approve", "reject":
		if a.id == "" || a.actor == "" || a.reason == "" {
			err = fmt.Errorf("suspense %s needs -id, -actor and -reason", a.sub)
		}
	case "sync":
		if a.date, err = time.Parse(time.DateOnly, date); err != nil {
			err = fmt.Errorf("suspense sync: -date %q, want YYYY-MM-DD", date)
		}
	case "ageing":
		if a.asOf, err = time.Parse(time.DateOnly, asOf); err != nil {
			err = fmt.Errorf("suspense ageing: -as-of %q, want YYYY-MM-DD", asOf)
		} else if a.flagAfter < 0 {
			err = errors.New("suspense ageing: -flag-after must be 0 or more")
		}
	}
	return a, err
}

func suspenseCmd(ctx context.Context, args []string, lookup lookupFunc, readFile func(string) ([]byte, error), stdout io.Writer) (err error) {
	a, err := parseSuspense(args, time.Now())
	if err != nil {
		return err
	}
	needLedger := a.sub == "approve" || a.sub == "clear" || a.sub == "sync"
	cfg, err := loadSuspenseConfig(lookup, readFile, needLedger)
	if err != nil {
		return err
	}
	// Tracing is configured (above) only for the commands that call the ledger.
	tracing, err := otel.Setup(ctx, recon.Service, cfg.Tracing, cfg.LedgerTLS)
	if err != nil {
		return err
	}
	defer flush(ctx, tracing)
	ctx, end := otel.StartJob(ctx, tracing, "recon.suspense."+a.sub) // a.sub is one of parseSuspense's
	defer func() { end(err) }()
	pool, err := db.Open(ctx, db.Config{DSN: cfg.ReconURL, MaxConns: 2})
	if err != nil {
		return err
	}
	defer pool.Close()
	s := &recon.Suspense{Pool: pool, SettlementAccountID: cfg.SettlementAccountID, SuspenseAccountID: cfg.SuspenseAccountID,
		Currency: cfg.Currency, Logger: logging.WithTrace(logging.New(os.Stderr, recon.Service, slog.LevelInfo))}
	if needLedger {
		ltc, err := mtls.ClientConfig(cfg.LedgerTLS, cfg.LedgerServer)
		if err != nil {
			return err
		}
		conn, err := grpc.NewClient(cfg.LedgerAddr, append([]grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(ltc))}, tracing.DialOptions()...)...)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		s.Ledger = ledgerv1.NewLedgerServiceClient(conn)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var out any
	switch a.sub {
	case "propose":
		out, err = s.Propose(cctx, a.breakID, a.actor)
	case "approve":
		out, err = s.Approve(cctx, a.id, a.actor, a.reason)
	case "reject":
		out, err = s.Reject(cctx, a.id, a.actor, a.reason)
	case "clear":
		out, err = s.CloseBreak(cctx, a.breakID, a.actor)
	case "sync":
		var r recon.SyncResult
		r, err = s.Sync(cctx, a.date)
		out = map[string]any{"business_date": a.date.Format(time.DateOnly), "result": strings.TrimPrefix(r.String(), "suspense: ")}
	case "list":
		out, err = s.Items(cctx, a.all)
	case "ageing":
		out, err = s.Ageing(cctx, a.asOf, a.flagAfter)
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
