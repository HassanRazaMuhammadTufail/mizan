package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

// reconConfig is the reconcile step's configuration: the same settings as
// `recon run` and `recon suspense sync`, plus recon's own certificate for the
// ledger (eod's TLS_* certificate is "statements", which may not post).
type reconConfig struct {
	ReconURL            string
	PaymentsAddr        string // payments API, read as "recon"
	PaymentsServer      string
	LedgerTLS           mtls.Files
	RailURL, RailServer string
	RailTLS             mtls.Files
	// Accounts empty: the participant-wide camt.053 (StatementCurrency).
	Accounts            []string
	StatementCurrency   string
	SettlementAccountID string
	SuspenseAccountID   string
	Currency            string
}

var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

// reconConfigured reports whether reconciliation is configured: whether
// RECON_DATABASE_URL or RECON_DATABASE_URL_FILE is set.
func reconConfigured(lookup lookupFunc) bool {
	for _, k := range []string{"RECON_DATABASE_URL", "RECON_DATABASE_URL_FILE"} {
		if v, ok := lookup(k); ok && v != "" {
			return true
		}
	}
	return false
}

// loadReconConfig returns nil when reconciliation is not configured. Once it
// is, every setting it needs is required: a half-configured reconciler fails
// the run instead of reconciling less than it says.
func loadReconConfig(lookup lookupFunc, readFile func(string) ([]byte, error)) (*reconConfig, error) {
	if !reconConfigured(lookup) {
		return nil, nil
	}
	l := config.NewLoader(lookup, readFile)
	c := &reconConfig{
		ReconURL:       l.Secret("RECON_DATABASE_URL"),
		PaymentsAddr:   l.Required("PAYMENTS_ADDR"),
		PaymentsServer: l.Optional("PAYMENTS_SERVER_NAME", "payments"),
		LedgerTLS: mtls.Files{Cert: l.Required("RECON_TLS_CERT_FILE"), Key: l.Required("RECON_TLS_KEY_FILE"),
			CA: l.Required("TLS_CA_FILE")},
		RailURL:    l.Required("RAIL_URL"),
		RailServer: l.Optional("RAIL_SERVER_NAME", "simulators"),
		RailTLS: mtls.Files{Cert: l.Required("RAIL_TLS_CERT_FILE"), Key: l.Required("RAIL_TLS_KEY_FILE"),
			CA: l.Required("RAIL_TLS_CA_FILE")},
		SettlementAccountID: l.Required("RAIL_SETTLEMENT_ACCOUNT_ID"),
		SuspenseAccountID:   l.Required("SUSPENSE_ACCOUNT_ID"),
		Currency:            l.Optional("SUSPENSE_CURRENCY", "AED"),
	}
	// No list: the rail's participant-wide statement, which covers every
	// customer IBAN; a list reads those accounts' statements one at a time.
	accts := l.Optional("RAIL_STATEMENT_ACCOUNTS", "")
	c.StatementCurrency = l.Optional("RAIL_STATEMENT_CURRENCY", "AED")
	var errs []error
	if err := l.Err(); err != nil {
		errs = append(errs, err)
	}
	// Reconciliation reads payments over the API, as `recon run` does; a
	// leftover database URL is refused rather than silently unused.
	for _, k := range []string{"PAYMENTS_DATABASE_URL", "PAYMENTS_DATABASE_URL_FILE"} {
		if v, ok := lookup(k); ok && v != "" {
			errs = append(errs, errors.New(k+": reconciliation no longer reads the payments database; unset it and set PAYMENTS_ADDR"))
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
	for _, kv := range [][2]string{{"RAIL_SETTLEMENT_ACCOUNT_ID", c.SettlementAccountID}, {"SUSPENSE_ACCOUNT_ID", c.SuspenseAccountID}} {
		if _, err := uuid.Parse(kv[1]); kv[1] != "" && err != nil {
			errs = append(errs, errors.New(kv[0]+": not a uuid"))
		}
	}
	if c.SuspenseAccountID != "" && c.SuspenseAccountID == c.SettlementAccountID {
		errs = append(errs, errors.New("SUSPENSE_ACCOUNT_ID: must differ from RAIL_SETTLEMENT_ACCOUNT_ID"))
	}
	if !currencyRE.MatchString(c.Currency) {
		errs = append(errs, errors.New("SUSPENSE_CURRENCY: want an ISO 4217 code"))
	}
	if !currencyRE.MatchString(c.StatementCurrency) {
		errs = append(errs, errors.New("RAIL_STATEMENT_CURRENCY: want an ISO 4217 code"))
	}
	return c, errors.Join(errs...)
}

// reconParts are what the reconciler is built from, opened by openReconciler
// (or by a test).
type reconParts struct {
	Rail                recon.StatementSource
	Payments            recon.PaymentSource
	Ledger              ledgerv1.LedgerServiceClient // as service "recon"
	Pool                *pgxpool.Pool                // recon's database, a member of mizan_recon_app
	SettlementAccountID string
	SuspenseAccountID   string
	Currency            string
	Logger              *slog.Logger
}

// newReconciler is the reconcile step: match the date, store the report,
// then move the breaks to suspense (propose; post approved items; clear
// items of resolved breaks).
func newReconciler(p reconParts) *recon.Reconciler {
	return &recon.Reconciler{
		Rail:                p.Rail,
		Ledger:              recon.GRPCLedger{Client: p.Ledger, SettlementAccountID: p.SettlementAccountID},
		Payments:            p.Payments,
		Store:               recon.PGStore{Pool: p.Pool},
		SettlementAccountID: p.SettlementAccountID,
		Logger:              p.Logger,
		Suspense: &recon.Suspense{Pool: p.Pool, Ledger: p.Ledger, SettlementAccountID: p.SettlementAccountID,
			SuspenseAccountID: p.SuspenseAccountID, Currency: p.Currency, Logger: p.Logger},
	}
}

// openReconciler opens recon's database, the ledger and payments as
// "recon" and the rail, and returns the reconciler and a func that closes
// them.
func openReconciler(ctx context.Context, c *reconConfig, ledgerAddr, ledgerServer string, logger *slog.Logger, opts ...grpc.DialOption) (*recon.Reconciler, func(), error) {
	var closers []func()
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	fail := func(err error) (*recon.Reconciler, func(), error) { closeAll(); return nil, nil, err }
	reconPool, err := db.Open(ctx, db.Config{DSN: c.ReconURL, MaxConns: 2})
	if err != nil {
		return fail(err)
	}
	closers = append(closers, reconPool.Close)
	ltc, err := mtls.ClientConfig(c.LedgerTLS, ledgerServer)
	if err != nil {
		return fail(err)
	}
	conn, err := grpc.NewClient(ledgerAddr, append([]grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(ltc))}, opts...)...)
	if err != nil {
		return fail(err)
	}
	closers = append(closers, func() { _ = conn.Close() })
	ptc, err := mtls.ClientConfig(c.LedgerTLS, c.PaymentsServer)
	if err != nil {
		return fail(err)
	}
	payConn, err := grpc.NewClient(c.PaymentsAddr, grpc.WithTransportCredentials(credentials.NewTLS(ptc)))
	if err != nil {
		return fail(err)
	}
	closers = append(closers, func() { _ = payConn.Close() })
	rtc, err := mtls.ClientConfig(c.RailTLS, c.RailServer)
	if err != nil {
		return fail(err)
	}
	rc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: rtc}}
	r := newReconciler(reconParts{
		Rail:     recon.RailStatements{BaseURL: c.RailURL, Client: rc, Accounts: c.Accounts, Currency: c.StatementCurrency},
		Payments: recon.GRPCPayments{Client: paymentsv1.NewPaymentServiceClient(payConn)},
		Ledger:   ledgerv1.NewLedgerServiceClient(conn), Pool: reconPool,
		SettlementAccountID: c.SettlementAccountID, SuspenseAccountID: c.SuspenseAccountID, Currency: c.Currency, Logger: logger,
	})
	return r, closeAll, nil
}

// reconOff is the reconcile step when reconciliation is not configured. It
// is not a pass: its outcome is NOT BUILT, so the report lists reconcile
// among the steps that did nothing.
type reconOff struct{}

const reconOffMsg = "reconciliation not configured (RECON_DATABASE_URL unset); nothing was reconciled and no break went to suspense for "

func (reconOff) Reconcile(_ context.Context, date time.Time) (string, error) {
	return eod.NotBuilt(reconOffMsg + eod.DateString(date)), nil
}

var _ eod.Reconciler = reconOff{}
