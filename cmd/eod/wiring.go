package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// closeCallTimeout bounds one CloseBusinessDay call.
const closeCallTimeout = 30 * time.Second

// closeConfig is the close step's certificate: the ledger lets only service
// "eod" close a day, and TLS_CERT_FILE is "statements", which may not.
type closeConfig struct{ TLS mtls.Files }

// closeConfigured reports whether EOD_TLS_CERT_FILE or EOD_TLS_KEY_FILE is set.
func closeConfigured(lookup lookupFunc) bool {
	return anySet(lookup, "EOD_TLS_CERT_FILE", "EOD_TLS_KEY_FILE")
}

func anySet(lookup lookupFunc, keys ...string) bool {
	for _, k := range keys {
		if v, ok := lookup(k); ok && v != "" {
			return true
		}
	}
	return false
}

// loadCloseConfig returns nil when neither EOD_TLS_* variable is set: the
// close step then waits for the ledger's own cut-off. Once either is set,
// both are required (the CA is TLS_CA_FILE).
func loadCloseConfig(lookup lookupFunc, readFile func(string) ([]byte, error)) (*closeConfig, error) {
	if !closeConfigured(lookup) {
		return nil, nil
	}
	l := config.NewLoader(lookup, readFile)
	c := &closeConfig{TLS: mtls.Files{Cert: l.Required("EOD_TLS_CERT_FILE"), Key: l.Required("EOD_TLS_KEY_FILE"),
		CA: l.Required("TLS_CA_FILE")}}
	return c, l.Err()
}

// productConfig is the product step's configuration, the engine's own
// (cmd/product): the book, and the "product" certificate for the ledger.
// The engine has no database; it calls only the ledger.
type productConfig struct {
	BookFile string
	TLS      mtls.Files
	Supplier string
}

// productConfigured reports whether PRODUCT_BOOK_FILE is set.
func productConfigured(lookup lookupFunc) bool { return anySet(lookup, "PRODUCT_BOOK_FILE") }

// loadProductConfig returns nil when PRODUCT_BOOK_FILE is unset. Once it is,
// PRODUCT_TLS_CERT_FILE and PRODUCT_TLS_KEY_FILE are required (CA:
// TLS_CA_FILE), so a half-configured engine fails the run.
func loadProductConfig(lookup lookupFunc, readFile func(string) ([]byte, error)) (*productConfig, error) {
	if !productConfigured(lookup) {
		return nil, nil
	}
	l := config.NewLoader(lookup, readFile)
	c := &productConfig{
		BookFile: l.Required("PRODUCT_BOOK_FILE"),
		TLS: mtls.Files{Cert: l.Required("PRODUCT_TLS_CERT_FILE"), Key: l.Required("PRODUCT_TLS_KEY_FILE"),
			CA: l.Required("TLS_CA_FILE")},
		Supplier: l.Optional("SUPPLIER_ACCOUNT_CODE", ""),
	}
	return c, l.Err()
}

func gdate(d time.Time) *date.Date {
	return &date.Date{Year: int32(d.Year()), Month: int32(d.Month()), Day: int32(d.Day())} //nolint:gosec // calendar fields fit
}

// rpcCloser is eod.DayCloser through the ledger's CloseBusinessDay, which
// closes the named day only if it is the open one and answers success for a
// day that is already closed.
type rpcCloser struct{ ledger ledgerv1.LedgerServiceClient }

// CloseDay implements eod.DayCloser.
func (c rpcCloser) CloseDay(ctx context.Context, d time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, closeCallTimeout)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, ledgersvc.ActorHeader, "system:eod")
	_, err := c.ledger.CloseBusinessDay(ctx, &ledgerv1.CloseBusinessDayRequest{BusinessDate: gdate(d)})
	return err
}

// openCloser dials the ledger as "eod" and returns the closer and a func
// that closes the connection.
func openCloser(c *closeConfig, ledgerAddr, ledgerServer string, opts ...grpc.DialOption) (eod.DayCloser, func(), error) {
	tc, err := mtls.ClientConfig(c.TLS, ledgerServer)
	if err != nil {
		return nil, nil, err
	}
	conn, err := grpc.NewClient(ledgerAddr, append([]grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tc))}, opts...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("eod: dial ledger as eod: %w", err)
	}
	return rpcCloser{ledger: ledgerv1.NewLedgerServiceClient(conn)}, func() { _ = conn.Close() }, nil
}

// engineRunner is eod.ProductRunner over the product engine.
type engineRunner struct{ eng *product.Engine }

// RunDay implements eod.ProductRunner. Any contract failure fails the step.
func (r engineRunner) RunDay(ctx context.Context, d time.Time) (string, error) {
	rep, err := r.eng.RunDay(ctx, d)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d contracts, %d posted, %d replayed", rep.Contracts, rep.Posted, rep.Replayed), nil
}

// openProduct loads the book and builds the engine over the ledger as
// "product", returning the runner and a func that closes the connection.
func openProduct(c *productConfig, ledgerAddr, ledgerServer string, readFile func(string) ([]byte, error), logger *slog.Logger, opts ...grpc.DialOption) (eod.ProductRunner, func(), error) {
	raw, err := readFile(c.BookFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read product book: %w", err)
	}
	book, err := product.LoadBook(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, err
	}
	tc, err := mtls.ClientConfig(c.TLS, ledgerServer)
	if err != nil {
		return nil, nil, err
	}
	client, conn, err := ledgerclient.Dial(ledgerAddr, credentials.NewTLS(tc), opts...)
	if err != nil {
		return nil, nil, err
	}
	eng, err := product.NewEngine(product.Config{Ledger: client, Book: book, SupplierAccountCode: c.Supplier, Logger: logger,
		Products: []product.Product{product.WakalaSavingsV1(book), product.MurabahaV1()}})
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return engineRunner{eng: eng}, func() { _ = conn.Close() }, nil
}

// productOff is the product step when the engine is not configured. It is
// not a pass: its outcome is NOT BUILT, so the report lists product among
// the steps that did nothing. It posts nothing, so it also runs for a day the
// ledger has already closed (eod.InertProductRunner).
type productOff struct{}

const productOffMsg = "products not configured (PRODUCT_BOOK_FILE unset); no profit accrual, payout or Murabaha posting was made for "

// RunDay implements eod.ProductRunner.
func (productOff) RunDay(_ context.Context, d time.Time) (string, error) {
	return eod.NotBuilt(productOffMsg + eod.DateString(d)), nil
}

// PostsNothing implements eod.InertProductRunner.
func (productOff) PostsNothing() {}

var (
	_ eod.InertProductRunner = productOff{}
	_ eod.DayCloser          = rpcCloser{}
)
