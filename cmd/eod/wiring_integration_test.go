package main

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	ledgerstore "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// TestIntegrationEODClosesAndRunsProducts runs end of day for one date with
// the closer and the product runner built as cmd/eod builds them, against
// the real ledger (gRPC over mutual TLS, shipped policy and migrations) and
// the real product engine over a funded Wakala contract. The day is closed
// once, by the "eod" identity through CloseBusinessDay; the accrual is
// posted once; a rerun with an empty run log (and so every step run again)
// closes and posts nothing more; the ledger verifies clean.
func TestIntegrationEODClosesAndRunsProducts(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	quiet := slog.New(slog.DiscardHandler)
	ca := mtlstest.NewCA(t, "eod wiring test CA")
	scfg, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	srv := ledgersvc.NewGRPCServer(ledgersvc.New(ledgerstore.New(c.ledgerApp), ledgersvc.CertIdentity{}, quiet),
		ledgersvc.ServerOptions{Credentials: credentials.NewTLS(scfg), Policy: ledgersvc.LedgerPolicy(), Caller: ledgersvc.CertService, Logger: quiet})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(sc)
	})
	client := func(name string) ledgerv1.LedgerServiceClient {
		t.Helper()
		cfg, err := mtls.ClientConfig(ca.Issue(name), "ledger")
		if err != nil {
			t.Fatal(err)
		}
		conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return ledgerv1.NewLedgerServiceClient(conn)
	}
	one := func(q string, args ...any) (n int) {
		t.Helper()
		if err := c.ledgerOwner.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// The open day is d0; the contract is set up and funded on d0, which is
	// closed by the closer under test; eod then runs d1.
	d0 := time.Date(2026, 4, 9, 0, 0, 0, 0, time.UTC)
	d1 := d0.AddDate(0, 0, 1)
	if _, err := c.ledgerOwner.Exec(ctx, `UPDATE ledger.business_days SET business_date = $1 WHERE status = 'open'`, d0); err != nil {
		t.Fatal(err)
	}
	book := &product.MemoryBook{}
	contract := product.Contract{ID: uuid.New(), Product: product.WakalaCode, CustomerID: uuid.New(), Currency: money.Currency("AED")}
	book.Add(contract)
	if err := book.SetWakalaMonth(product.WakalaMonth{Month: "2026-04", ExpectedRate: "0.0325", PublishedOn: "2026-03-27", PoolReturn: "0.0325"}); err != nil {
		t.Fatal(err)
	}
	eng, err := product.NewEngine(product.Config{Ledger: ledgerclient.New(client("product")), Book: book,
		Products: []product.Product{product.WakalaSavingsV1(book)}, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	runner := engineRunner{eng: eng}
	if _, err := runner.RunDay(ctx, d0); err != nil {
		t.Fatalf("product set-up: %v", err)
	}
	savCode, _ := product.WakalaAccountCodes(contract)
	var savings, settle string
	if err := c.ledgerOwner.QueryRow(ctx, `SELECT (SELECT id::text FROM ledger.accounts WHERE code = $1),
		(SELECT id::text FROM ledger.accounts WHERE code = 'settlement:aani:AED')`, savCode).Scan(&savings, &settle); err != nil {
		t.Fatal(err)
	}
	if _, err := client("payments").Post(metadata.AppendToOutgoingContext(ctx, ledgersvc.ActorHeader, "system:payments"), &ledgerv1.PostRequest{
		IdempotencyKey: "fund-" + contract.ID.String(), Code: "payment_in", Entries: []*ledgerv1.Entry{
			{AccountId: settle, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 1_000_000, Currency: "AED"},
			{AccountId: savings, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: 1_000_000, Currency: "AED"}}}); err != nil {
		t.Fatalf("fund: %v", err)
	}
	closer := rpcCloser{ledger: client("eod")}
	if err := closer.CloseDay(ctx, d0); err != nil {
		t.Fatalf("close %s: %v", eod.DateString(d0), err)
	}

	cfg := eod.Config{Ledger: eod.PGLedgerView{Pool: c.ledgerReader}, Closer: closer, Product: runner, SkipSeal: true,
		Reconciler: reconOff{}, Poll: 100 * time.Millisecond}
	runDay := func(st eod.Store, owner string) eod.Report {
		t.Helper()
		o, err := eod.New(st, cfg.Plan, eod.Options{Owner: owner, LeaseTTL: 30 * time.Second, Backoff: 50 * time.Millisecond,
			MaxWait: time.Minute, Logger: quiet})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := o.Run(ctx, d1)
		if err != nil || !rep.Complete {
			t.Fatalf("eod %s: %v %+v", owner, err, rep)
		}
		return rep
	}
	outcome := func(rep eod.Report, step string) string {
		for _, s := range rep.Steps {
			if s.Step == step {
				return s.Outcome
			}
		}
		t.Fatalf("no step %s in %+v", step, rep)
		return ""
	}

	rep := runDay(eod.PGStore{Pool: c.eodApp}, "orch-1")
	if p := outcome(rep, eod.StepProduct); eod.IsNotBuilt(p) || !strings.Contains(p, "1 contracts") {
		t.Errorf("product outcome %q", p)
	}
	for _, n := range rep.NotBuilt {
		if n == eod.StepProduct || n == eod.StepClose {
			t.Errorf("%s listed as not built", n)
		}
	}
	accruals := func() int {
		return one(`SELECT count(*) FROM ledger.transactions WHERE code = 'profit_accrual' AND effective_date = $1`, d1)
	}
	closes := func() int {
		return one(`SELECT count(*) FROM ledger.audit_log WHERE action = 'business_day.closed' AND service = 'eod' AND actor = 'system:eod'
			AND subject = $1`, eod.DateString(d1))
	}
	if n := accruals(); n != 1 {
		t.Fatalf("accruals dated %s: %d, want 1", eod.DateString(d1), n)
	}
	if n := closes(); n != 1 {
		t.Fatalf("closes of %s by eod: %d, want 1", eod.DateString(d1), n)
	}
	if n := one(`SELECT count(*) FROM ledger.business_days WHERE status = 'closed' AND business_date = $1`, d1); n != 1 {
		t.Fatalf("%s is not closed", eod.DateString(d1))
	}
	open := func() time.Time {
		var d time.Time
		if err := c.ledgerOwner.QueryRow(ctx, `SELECT business_date FROM ledger.business_days WHERE status = 'open'`).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	if got := open(); !got.Equal(d1.AddDate(0, 0, 1)) {
		t.Fatalf("open day after eod = %s", got.Format(time.DateOnly))
	}

	// The close and the engine run again directly, as an eod run that lost
	// its run log would: the close is a no-op success, and the engine finds
	// its postings already recorded and posts nothing.
	if err := closer.CloseDay(ctx, d1); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if out, err := runner.RunDay(ctx, d1); err != nil || !strings.Contains(out, "0 posted") {
		t.Fatalf("engine rerun for %s: %q %v", eod.DateString(d1), out, err)
	}
	if n := accruals(); n != 1 {
		t.Errorf("accruals after the rerun: %d, want 1", n)
	}
	if n := closes(); n != 1 {
		t.Errorf("closes after the rerun: %d, want 1", n)
	}
	if got := open(); !got.Equal(d1.AddDate(0, 0, 1)) {
		t.Errorf("open day after the rerun = %s", got.Format(time.DateOnly))
	}
	// Running eod for the date again with its run log is a no-op.
	runDay(eod.PGStore{Pool: c.eodApp}, "orch-2")
	if n := accruals(); n != 1 {
		t.Errorf("accruals after the eod rerun: %d, want 1", n)
	}
	if n := closes(); n != 1 {
		t.Errorf("closes after the eod rerun: %d, want 1", n)
	}

	rows, err := c.ledgerAuditor.Query(ctx, `SELECT problem || ' ' || coalesce(subject, '') FROM ledger.verify_ledger()`)
	if err != nil {
		t.Fatal(err)
	}
	if probs, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(probs) != 0 {
		t.Errorf("verify_ledger: %v %v", probs, err)
	}
}
