package product_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	ledgerstore "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// env is the real ledger (migrated Postgres, gRPC server with mutual TLS,
// CertIdentity and LedgerPolicy) plus clients holding certificates for
// "product", "payments" and "customers".
type env struct {
	t        *testing.T
	ctx      context.Context
	db       ledgertest.DB
	product  ledgerv1.LedgerServiceClient
	payments ledgerv1.LedgerServiceClient
	aani     string
}

func newEnv(t *testing.T, openDay time.Time) *env {
	t.Helper()
	ctx := context.Background()
	ldb := ledgertest.New(t)
	if _, err := ldb.Owner.Exec(ctx, pendingLedgerCodes); err != nil {
		t.Fatalf("pending ledger codes: %v", err)
	}

	// No posting exists yet, so the open day can simply be moved.
	if _, err := ldb.Owner.Exec(ctx, "UPDATE ledger.business_days SET business_date = $1 WHERE status = 'open'", openDay); err != nil {
		t.Fatal(err)
	}

	ca := mtlstest.NewCA(t, "mizan-test-ca")
	scfg, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.DiscardHandler)
	srv := ledgersvc.NewGRPCServer(ledgersvc.New(ledgerstore.New(ldb.App), ledgersvc.CertIdentity{}, quiet),
		ledgersvc.ServerOptions{Credentials: credentials.NewTLS(scfg), Policy: ledgersvc.LedgerPolicy(),
			Caller: ledgersvc.CertService, Logger: quiet})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(sctx)
	})
	dial := func(name string) ledgerv1.LedgerServiceClient {
		ccfg, err := mtls.ClientConfig(ca.Issue(name), "ledger")
		if err != nil {
			t.Fatal(err)
		}
		conn, err := grpc.NewClient("passthrough:///"+ln.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(ccfg)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return ledgerv1.NewLedgerServiceClient(conn)
	}
	e := &env{t: t, ctx: ctx, db: ldb, product: dial("product"), payments: dial("payments")}
	var aani string
	if err := ldb.Owner.QueryRow(ctx, "SELECT id::text FROM ledger.accounts WHERE code = 'settlement:aani:AED'").Scan(&aani); err != nil {
		t.Fatal(err)
	}
	e.aani = aani
	return e
}

func (e *env) engine(c ledgerv1.LedgerServiceClient, book *product.MemoryBook, products ...product.Product) *product.Engine {
	e.t.Helper()
	if len(products) == 0 {
		products = []product.Product{product.WakalaSavingsV1(book), product.MurabahaV1()}
	}
	eng, err := product.NewEngine(product.Config{
		Ledger: ledgerclient.New(c), Book: book, Products: products,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return eng
}

// fund credits a customer account from the Aani settlement account, as
// payments does for an incoming payment.
func (e *env) fund(acct string, amt int64) {
	e.t.Helper()
	ctx := metadata.AppendToOutgoingContext(e.ctx, "x-mizan-actor", "system:test")
	if _, err := e.payments.Post(ctx, &ledgerv1.PostRequest{
		IdempotencyKey: "fund-" + uuid.NewString(), Code: "payment_in",
		Entries: []*ledgerv1.Entry{
			{AccountId: e.aani, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: amt, Currency: "AED"},
			{AccountId: acct, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: amt, Currency: "AED"},
		},
	}); err != nil {
		e.t.Fatalf("fund: %v", err)
	}
}

// closeDay closes the open business day, as the ledger's day-close worker
// does, and opens the next.
func (e *env) closeDay() {
	e.t.Helper()
	tx, err := e.db.Owner.Begin(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	if _, err := tx.Exec(e.ctx, "SELECT set_config('mizan.service', 'ledger', true), set_config('mizan.actor', 'system:test-eod', true)"); err != nil {
		e.t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, "SELECT ledger.close_business_day()"); err != nil {
		e.t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// balance reads the exact posted balance by code (hot accounts included:
// the view adds the waiting deltas).
func (e *env) balance(code string) int64 {
	e.t.Helper()
	var b int64
	if err := e.db.Owner.QueryRow(e.ctx, "SELECT posted_balance FROM ledger.account_balances WHERE code = $1", code).Scan(&b); err != nil {
		e.t.Fatalf("balance %s: %v", code, err)
	}
	return b
}

func (e *env) accountID(code string) string {
	e.t.Helper()
	var id string
	if err := e.db.Owner.QueryRow(e.ctx, "SELECT id::text FROM ledger.accounts WHERE code = $1", code).Scan(&id); err != nil {
		e.t.Fatalf("account %s: %v", code, err)
	}
	return id
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.Owner.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) verifyLedger() {
	e.t.Helper()
	rows, err := e.db.Owner.Query(e.ctx, "SELECT problem, subject FROM ledger.verify_ledger()")
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var p, s string
		if err := rows.Scan(&p, &s); err != nil {
			e.t.Fatal(err)
		}
		e.t.Errorf("verify_ledger: %s %s", p, s)
		n++
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	e.t.Logf("verify_ledger(): %d problems", n)
}

// crashing forwards to the ledger until armed; then the failAt-th Post is
// forwarded (the ledger commits it) but its response is lost, and every
// later call fails, as if the process died there.
type crashing struct {
	ledgerv1.LedgerServiceClient
	mu     sync.Mutex
	failAt int // 0: not armed
	calls  int
}

var errCrash = errors.New("simulated crash: response lost")

func (c *crashing) Post(ctx context.Context, in *ledgerv1.PostRequest, opts ...grpc.CallOption) (*ledgerv1.Transaction, error) {
	c.mu.Lock()
	armed := c.failAt > 0
	if armed {
		c.calls++
	}
	n := c.calls
	c.mu.Unlock()
	if armed && n > c.failAt {
		return nil, errCrash
	}
	t, err := c.LedgerServiceClient.Post(ctx, in, opts...)
	if armed && n == c.failAt {
		return nil, errCrash
	}
	return t, err
}

func TestWakalaMonth(t *testing.T) {
	e := newEnv(t, product.Date(2026, 12, 31))
	cur := money.Currency("AED")
	a := product.Contract{ID: uuid.New(), Product: product.WakalaCode, CustomerID: uuid.New(), Currency: cur}
	b := product.Contract{ID: uuid.New(), Product: product.WakalaCode, CustomerID: uuid.New(), Currency: cur}
	book := &product.MemoryBook{}
	book.Add(a, b)
	// The pool return equals the expected rate, so the true-up is zero and
	// January pays exactly the expected profit.
	if err := book.SetWakalaMonth(product.WakalaMonth{Month: "2027-01", ExpectedRate: "0.0325",
		PublishedOn: "2026-12-20", PoolReturn: "0.0325"}); err != nil {
		t.Fatal(err)
	}
	crash := &crashing{LedgerServiceClient: e.product}
	eng, flaky := e.engine(e.product, book), e.engine(crash, book)

	// 31 Dec: set-up (accounts open, nothing to accrue), then the deposits.
	if _, err := eng.RunDay(e.ctx, product.Date(2026, 12, 31)); err != nil {
		t.Fatal(err)
	}
	aSav, aPay := product.WakalaAccountCodes(a)
	bSav, bPay := product.WakalaAccountCodes(b)
	e.fund(e.accountID(aSav), 1_000_000) // AED 10,000.00: the worked example
	e.fund(e.accountID(bSav), 250_000)   // AED 2,500.00
	e.closeDay()

	for d := 1; d <= 31; d++ {
		day := product.Date(2027, 1, d)
		if d == 15 {
			// Crash on contract a's new accrual for the 15th (the 15th Post of
			// the run: days 1-14 replay first). Contract b is never reached.
			crash.failAt = 15
			rep, err := flaky.RunDay(e.ctx, day)
			if !errors.Is(err, errCrash) {
				t.Fatalf("day 15 crash run: err = %v", err)
			}
			t.Logf("crashed run: %+v", rep)
		}
		rep, err := eng.RunDay(e.ctx, day)
		if err != nil {
			t.Fatalf("%s: %v", day.Format(time.DateOnly), err)
		}
		want := 2 // one accrual per contract
		if d == 15 {
			want = 1 // a's accrual for the 15th was committed before the crash
		}
		if d == 31 {
			want = 4 // and the two payouts
		}
		if rep.Posted != want {
			t.Fatalf("%s: posted %d, want %d", day.Format(time.DateOnly), rep.Posted, want)
		}
		again, err := eng.RunDay(e.ctx, day)
		if err != nil || again.Posted != 0 {
			t.Fatalf("%s rerun: posted %d, err %v; want nothing new", day.Format(time.DateOnly), again.Posted, err)
		}
		e.closeDay()
	}

	rate, err := money.ParseRate("0.0325")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		code, sav, pay string
		principal      int64
		handWorked     int64
	}{
		// 1,000,000 x 0.0325 x 31/365 = 2760.27 fils -> 2760 (design note).
		{a.ID.String(), aSav, aPay, 1_000_000, 2760},
		// 250,000 x 0.0325 x 31/365 = 690.07 fils -> 690.
		{b.ID.String(), bSav, bPay, 250_000, 690},
	} {
		daily, err := money.DailyPostings(money.Amount{Minor: c.principal, Currency: cur}, rate,
			product.Date(2027, 1, 1), product.Date(2027, 2, 1), money.Actual365Fixed, money.HalfEven)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for i, p := range daily {
			k := "wakala_savings:" + c.code + ":accrual:" + p.Date.Format(time.DateOnly)
			var amt int64
			if err := e.db.Owner.QueryRow(e.ctx, `SELECT e.amount FROM ledger.transactions t
				JOIN ledger.entries e ON e.transaction_id = t.id AND e.side = 'credit'
				WHERE t.initiated_service = 'product' AND t.idempotency_key = $1`, k).Scan(&amt); err != nil {
				t.Fatalf("day %d: %v", i+1, err)
			}
			if amt != p.Amount.Minor {
				t.Errorf("%s day %d: ledger %d, money.DailyPostings %d", c.code, i+1, amt, p.Amount.Minor)
			}
			sum += p.Amount.Minor
		}
		if sum != c.handWorked {
			t.Errorf("money total %d, hand-worked %d", sum, c.handWorked)
		}
		if got := e.balance(c.sav); got != c.principal+c.handWorked {
			t.Errorf("savings %d, want %d", got, c.principal+c.handWorked)
		}
		if got := e.balance(c.pay); got != 0 {
			t.Errorf("profit payable %d after payout, want 0", got)
		}
		if n := e.count(`SELECT count(*) FROM ledger.transactions WHERE idempotency_key LIKE $1`,
			"wakala_savings:"+c.code+":%"); n != 32 {
			t.Errorf("%d transactions, want 31 accruals and 1 payout, each exactly once", n)
		}
	}
	if got := e.balance("expense:profit:wakala:AED"); got != 2760+690 {
		t.Errorf("profit expense %d, want %d", got, 2760+690)
	}
	e.verifyLedger()
}

func TestMurabahaSchedule(t *testing.T) {
	e := newEnv(t, product.Date(2027, 1, 1))
	cur := money.Currency("AED")
	cust := uuid.New()
	// The customer's current account, opened by the customers service in
	// real life; here by product's client with the same attributes.
	current, err := ledgerclient.New(e.product).OpenAccount(e.ctx, &ledgerv1.OpenAccountRequest{
		Code: "cust:" + cust.String() + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED", CustomerId: cust.String(),
		ProductCode: "current", BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := product.Contract{ID: uuid.New(), Product: product.MurabahaCode, CustomerID: cust, Currency: cur,
		Murabaha: &product.MurabahaTerms{CustomerAccountID: current, CostMinor: 1_200_000, ProfitMinor: 60_000,
			Instalments: 6, FirstDue: "2027-01-31", LateChargeMinor: 10_000}}
	book := &product.MemoryBook{}
	book.Add(c)
	eng := e.engine(e.product, book)
	sched, err := product.MurabahaV1().Schedule(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range sched.Instalments {
		t.Logf("instalment %d due %s total %d cost %d profit %d", in.Number, in.Due.Format(time.DateOnly),
			in.Total.Minor, in.Cost.Minor, in.Profit.Minor)
	}
	asset, recv, deferred := product.MurabahaAccountCodes(c)
	e.fund(current.String(), 420_000) // instalments 1 and 2 only

	runDates := map[time.Time]bool{product.Date(2027, 1, 1): true, product.Date(2027, 4, 9): true,
		product.Date(2027, 4, 10): true, product.Date(2027, 4, 20): true}
	for _, in := range sched.Instalments {
		runDates[in.Due] = true
		runDates[in.Due.AddDate(0, 0, 1)] = true
	}
	var releasedByMarch int64
	for day := product.Date(2027, 1, 1); !day.After(product.Date(2027, 6, 30)); day = day.AddDate(0, 0, 1) {
		switch day {
		case product.Date(2027, 4, 10): // instalment 3 (due 31 March) paid 10 days late, past the 7 days' grace
			e.fund(current.String(), 220_000)
		case product.Date(2027, 4, 20):
			e.fund(current.String(), 630_000)
		}
		if !runDates[day] {
			// The engine catches up on its next run; days without a due date
			// or a payment change nothing, so they are only closed.
			e.closeDay()
			continue
		}
		rep, err := eng.RunDay(e.ctx, day)
		if err != nil {
			t.Fatalf("%s: %v", day.Format(time.DateOnly), err)
		}
		if day.Equal(product.Date(2027, 1, 1)) {
			if got := e.balance(recv); got != 1_260_000 {
				t.Fatalf("receivable after sale %d", got)
			}
			if got := e.balance(deferred); got != 60_000 {
				t.Fatalf("deferred profit after sale %d", got)
			}
		}
		if day.Equal(product.Date(2027, 4, 9)) {
			if got := e.balance("suspense:charity:AED"); got != 0 {
				t.Fatalf("late charge before the overdue instalment was paid: %d", got)
			}
			releasedByMarch = 60_000 - e.balance(deferred)
		}
		again, err := eng.RunDay(e.ctx, day)
		if err != nil || again.Posted != 0 {
			t.Fatalf("%s rerun: posted %d (first run %d), err %v", day.Format(time.DateOnly), again.Posted, rep.Posted, err)
		}
		e.closeDay()
	}

	var want int64
	for _, in := range sched.Instalments[:3] {
		want += in.Profit.Minor
	}
	if releasedByMarch != want {
		t.Errorf("profit released by 9 April %d, want %d (instalments 1-3, released on due dates whether paid or not)", releasedByMarch, want)
	}
	for code, w := range map[string]int64{
		asset: 0, recv: 0, deferred: 0, // fully collected and released
		"income:profit:murabaha:AED":     60_000, // all the profit, none of the late charge
		"suspense:charity:AED":           10_000, // one late charge
		"cust:" + cust.String() + ":AED": 0,
	} {
		if got := e.balance(code); got != w {
			t.Errorf("%s = %d, want %d", code, got, w)
		}
	}
	if n := e.count(`SELECT count(*) FROM ledger.transactions WHERE code = 'late_payment_charity'`); n != 1 {
		t.Errorf("%d late charges, want 1", n)
	}
	if n := e.count(`SELECT count(*) FROM ledger.transactions WHERE idempotency_key LIKE $1`, "murabaha:"+c.ID.String()+":%"); n != 2+6+6+1 {
		t.Errorf("%d Murabaha transactions, want purchase, sale, 6 releases, 6 instalments, 1 late charge", n)
	}
	e.verifyLedger()
}
