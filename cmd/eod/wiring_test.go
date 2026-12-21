package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
)

func TestCloseConfig(t *testing.T) {
	// Absent: off, in the run config and for the operator commands.
	c, err := loadConfig(env(baseRun()), noFile, true)
	if err != nil || c.Close != nil {
		t.Fatalf("absent: %+v %v", c.Close, err)
	}
	// Present: both files, the CA from TLS_CA_FILE.
	kv := baseRun()
	kv["EOD_TLS_CERT_FILE"], kv["EOD_TLS_KEY_FILE"] = "/eod.crt", "/eod.key"
	c, err = loadConfig(env(kv), noFile, true)
	if err != nil || c.Close == nil || c.Close.TLS.Cert != "/eod.crt" || c.Close.TLS.Key != "/eod.key" || c.Close.TLS.CA != "/a" {
		t.Fatalf("present: %+v %v", c.Close, err)
	}
	// Half: refused, naming the missing one.
	kv = baseRun()
	kv["EOD_TLS_CERT_FILE"] = "/eod.crt"
	if _, err = loadConfig(env(kv), noFile, true); err == nil || !strings.Contains(err.Error(), "EOD_TLS_KEY_FILE") {
		t.Errorf("half: %v", err)
	}
	// The operator commands never need it.
	if c, err := loadConfig(env(map[string]string{"EOD_DATABASE_URL": "postgres://x", "EOD_TLS_CERT_FILE": "/c"}), noFile, false); err != nil || c.Close != nil {
		t.Errorf("operator: %+v %v", c.Close, err)
	}
}

func TestProductConfig(t *testing.T) {
	c, err := loadConfig(env(baseRun()), noFile, true)
	if err != nil || c.Product != nil {
		t.Fatalf("absent: %+v %v", c.Product, err)
	}
	kv := baseRun()
	kv["PRODUCT_BOOK_FILE"], kv["PRODUCT_TLS_CERT_FILE"], kv["PRODUCT_TLS_KEY_FILE"] = "/book.json", "/p.crt", "/p.key"
	kv["SUPPLIER_ACCOUNT_CODE"] = "settlement:aani:AED"
	c, err = loadConfig(env(kv), noFile, true)
	if err != nil || c.Product == nil || c.Product.BookFile != "/book.json" || c.Product.TLS.Cert != "/p.crt" ||
		c.Product.TLS.Key != "/p.key" || c.Product.TLS.CA != "/a" || c.Product.Supplier != "settlement:aani:AED" {
		t.Fatalf("present: %+v %v", c.Product, err)
	}
	// A book without the product certificate is refused, not run half-wired.
	kv = baseRun()
	kv["PRODUCT_BOOK_FILE"] = "/book.json"
	_, err = loadConfig(env(kv), noFile, true)
	if err == nil || !strings.Contains(err.Error(), "PRODUCT_TLS_CERT_FILE") || !strings.Contains(err.Error(), "PRODUCT_TLS_KEY_FILE") {
		t.Errorf("half: %v", err)
	}
}

// A product step without the engine is NOT BUILT and says products are not
// configured: never a pass.
func TestProductOff(t *testing.T) {
	out, err := productOff{}.RunDay(context.Background(), time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC))
	if err != nil || !eod.IsNotBuilt(out) || !strings.Contains(out, "products not configured") || !strings.Contains(out, "2026-04-10") {
		t.Errorf("%q %v", out, err)
	}
}

type fakeLedger struct {
	ledgerv1.LedgerServiceClient
	req   *ledgerv1.CloseBusinessDayRequest
	actor []string
	err   error
}

func (f *fakeLedger) CloseBusinessDay(ctx context.Context, r *ledgerv1.CloseBusinessDayRequest, _ ...grpc.CallOption) (*ledgerv1.BusinessDay, error) {
	f.req = r
	md, _ := metadata.FromOutgoingContext(ctx)
	f.actor = md.Get(ledgersvc.ActorHeader)
	return &ledgerv1.BusinessDay{}, f.err
}

func TestRPCCloser(t *testing.T) {
	f := &fakeLedger{}
	if err := (rpcCloser{ledger: f}).CloseDay(context.Background(), time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	d := f.req.GetBusinessDate()
	if d.GetYear() != 2026 || d.GetMonth() != 4 || d.GetDay() != 10 || len(f.actor) != 1 || f.actor[0] != "system:eod" {
		t.Errorf("request %v actor %v", f.req, f.actor)
	}
	f.err = errors.New("boom")
	if err := (rpcCloser{ledger: f}).CloseDay(context.Background(), time.Now()); err == nil {
		t.Error("an error from the ledger was swallowed")
	}
}
