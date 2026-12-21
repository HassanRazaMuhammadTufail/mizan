// Command product runs the product engine for one business date and exits:
// it sets up every contract in the book and runs each product's daily hook
// (Wakala profit accrual, month-end true-up, payout and early closure;
// Murabaha profit release and suspension, instalments, late charges and
// early settlement). It calls only the ledger, over mutual TLS as
// "product". Rerunning a date posts only what is missing, so a scheduler
// can simply run it again after a failure.
//
// It runs no outbox publisher: it has no database. Its contract events
// (accrual posted, profit distributed) are written by the ledger in the
// transaction of each posting and published on ledger.events.v1
// (docs/design/events.md).
//
// Configuration (environment):
//
//	RUN_DATE             business date YYYY-MM-DD; default today in Asia/Dubai.
//	                     Must be the ledger's open business day.
//	PRODUCT_BOOK_FILE    the book (required): a JSON array of contracts, or an object
//	                     {"contracts": [...], "wakala_months": [...]} that also holds
//	                     the Wakala rates published each month; see product.LoadBook
//	LEDGER_ADDR          the ledger's gRPC address, host:port (required)
//	LEDGER_SERVER_NAME   the name the ledger's certificate must carry, default "ledger"
//	TLS_CERT_FILE        this service's certificate (PEM), CN "product"
//	TLS_KEY_FILE         its private key (PEM)
//	TLS_CA_FILE          the CA the ledger's certificate must chain to
//	GRPC_INSECURE_FOR_TESTS  "true" calls the ledger in plaintext. Tests only.
//	SUPPLIER_ACCOUNT_CODE    settlement account Murabaha purchases are paid from,
//	                     default settlement:aani:<currency>
//	LOG_LEVEL            debug, info, warn or error, default info
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	_ "time/tzdata" // Asia/Dubai must load in a minimal image

	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

type productConfig struct {
	Date             time.Time
	BookFile         string
	LedgerAddr       string
	LedgerServerName string
	Insecure         bool
	TLS              mtls.Files
	Supplier         string
	LogLevel         slog.Level
}

func loadConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error), now time.Time) (productConfig, error) {
	l := config.NewLoader(lookup, readFile)
	var problems []error
	c := productConfig{
		BookFile:         l.Required("PRODUCT_BOOK_FILE"),
		LedgerAddr:       l.Required("LEDGER_ADDR"),
		LedgerServerName: l.Optional("LEDGER_SERVER_NAME", "ledger"),
		Supplier:         l.Optional("SUPPLIER_ACCOUNT_CODE", ""),
	}
	insecure, err := strconv.ParseBool(l.Optional("GRPC_INSECURE_FOR_TESTS", "false"))
	if err != nil {
		problems = append(problems, errors.New("GRPC_INSECURE_FOR_TESTS (want true or false)"))
	}
	c.Insecure = insecure
	if !c.Insecure {
		c.TLS = mtls.LoadFiles(l)
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	dubai, err := time.LoadLocation("Asia/Dubai")
	if err != nil {
		return c, err
	}
	today := now.In(dubai)
	ds := l.Optional("RUN_DATE", today.Format(time.DateOnly))
	if c.Date, err = product.ParseDate(ds); err != nil {
		problems = append(problems, errors.New("RUN_DATE (want YYYY-MM-DD)"))
	}
	var errs []error
	if err := l.Err(); err != nil {
		errs = append(errs, err)
	}
	if len(problems) > 0 {
		errs = append(errs, fmt.Errorf("config: invalid: %w", errors.Join(problems...)))
	}
	return c, errors.Join(errs...)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "product:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := loadConfig(os.LookupEnv, os.ReadFile, time.Now())
	if err != nil {
		return err
	}
	log := logging.New(os.Stdout, ledgerclient.ServiceName, cfg.LogLevel)
	slog.SetDefault(log)

	raw, err := os.ReadFile(cfg.BookFile) //nolint:gosec // the path is the operator's own configuration
	if err != nil {
		return fmt.Errorf("read book: %w", err)
	}
	book, err := product.LoadBook(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	var creds credentials.TransportCredentials
	if cfg.Insecure {
		log.Warn("GRPC_INSECURE_FOR_TESTS=true: calling the ledger in PLAINTEXT. Tests only; never deploy this.")
	} else {
		tcfg, err := mtls.ClientConfig(cfg.TLS, cfg.LedgerServerName)
		if err != nil {
			return err
		}
		creds = credentials.NewTLS(tcfg)
	}
	ledger, conn, err := ledgerclient.Dial(cfg.LedgerAddr, creds)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	eng, err := product.NewEngine(product.Config{
		Ledger: ledger, Book: book, SupplierAccountCode: cfg.Supplier, Logger: log,
		Products: []product.Product{product.WakalaSavingsV1(book), product.MurabahaV1()},
	})
	if err != nil {
		return err
	}
	_, err = eng.RunDay(ctx, cfg.Date)
	return err
}
