package product_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// pendingLedgerCodes is the proposed ledger migration
// 00004_product_codes_p9.sql (docs/design/product-engine.md, "Ledger
// migration needed"), applied the way goose would apply it. Until the
// ledger carries the migration the tests add the codes themselves; once it
// does, ON CONFLICT makes this a no-op.
const pendingLedgerCodes = `INSERT INTO ledger.txn_codes VALUES
 ('wakala_closure',            'Wakala early closure: reserves to savings, savings to the current account', '{product}', '{posted}', '{customer}'),
 ('murabaha_early_settlement', 'Murabaha early settlement: outstanding less the rebate (ibra'')',           '{product}', '{posted}', '{customer}')
ON CONFLICT (code) DO NOTHING`

// currentAccount opens a customer's current account, as the customers
// service does in real life; here by product's client with the same
// attributes.
func (e *env) currentAccount(cust uuid.UUID) uuid.UUID {
	e.t.Helper()
	id, err := ledgerclient.New(e.product).OpenAccount(e.ctx, &ledgerv1.OpenAccountRequest{
		Code: "cust:" + cust.String() + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED", CustomerId: cust.String(),
		ProductCode: "current", BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// transfer moves money between two customer accounts, as payments does for
// a customer's own transfer.
func (e *env) transfer(from, to string, amt int64) {
	e.t.Helper()
	ctx := metadata.AppendToOutgoingContext(e.ctx, "x-mizan-actor", "system:test")
	if _, err := e.payments.Post(ctx, &ledgerv1.PostRequest{
		IdempotencyKey: "transfer-" + uuid.NewString(), Code: "transfer",
		Entries: []*ledgerv1.Entry{
			{AccountId: from, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: amt, Currency: "AED"},
			{AccountId: to, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: amt, Currency: "AED"},
		},
	}); err != nil {
		e.t.Fatalf("transfer: %v", err)
	}
}

// keyAmount is the credit total of the product transaction with key k.
func (e *env) keyAmount(k string) int64 {
	e.t.Helper()
	var amt int64
	if err := e.db.Owner.QueryRow(e.ctx, `SELECT coalesce(sum(e.amount), 0) FROM ledger.transactions t
		JOIN ledger.entries e ON e.transaction_id = t.id AND e.side = 'credit'
		WHERE t.initiated_service = 'product' AND t.idempotency_key = $1`, k).Scan(&amt); err != nil {
		e.t.Fatal(err)
	}
	return amt
}

// TestWakalaTrueUpAndClosure runs the design note's worked example: AED
// 10,000.00 from 31 Dec; January's pool beats the expected rate (excess to
// the reserves), February's falls short and is declared two days late (the
// PER makes part of it good), a deposit and a withdrawal mid-February, and
// early closure on 15 March at March's lower expected rate.
func TestWakalaTrueUpAndClosure(t *testing.T) {
	e := newEnv(t, product.Date(2026, 12, 31))
	cust := uuid.New()
	current := e.currentAccount(cust)
	c := product.Contract{ID: uuid.New(), Product: product.WakalaCode, CustomerID: cust, Currency: "AED",
		Wakala: &product.WakalaTerms{CustomerAccountID: current, CloseOn: "2027-03-15"}}
	book := &product.MemoryBook{}
	book.Add(c)
	for _, m := range []product.WakalaMonth{
		{Month: "2027-01", ExpectedRate: "0.0325", PublishedOn: "2026-12-20", PoolReturn: "0.04"},
		{Month: "2027-02", ExpectedRate: "0.0325", PublishedOn: "2027-01-20"}, // pool return declared on 2 March
		{Month: "2027-03", ExpectedRate: "0.03", PublishedOn: "2027-02-20"},
	} {
		if err := book.SetWakalaMonth(m); err != nil {
			t.Fatal(err)
		}
	}
	eng := e.engine(e.product, book)
	sav, pay := product.WakalaAccountCodes(c)
	per, irr := product.WakalaReserveCodes(c)
	k := func(s string) string { return "wakala_savings:" + c.ID.String() + ":" + s }

	if _, err := eng.RunDay(e.ctx, product.Date(2026, 12, 31)); err != nil {
		t.Fatal(err)
	}
	e.fund(e.accountID(sav), 1_000_000)
	e.closeDay()

	wantPosted := map[time.Time]int{
		product.Date(2027, 1, 31): 3, // accrual, true-up (excess to reserves), payout
		product.Date(2027, 2, 28): 1, // accrual; the payout waits for the pool return
		product.Date(2027, 3, 1):  1,
		product.Date(2027, 3, 2):  3, // accrual, February's true-up (shortfall) and payout
		product.Date(2027, 3, 15): 4, // accrual, pro-rata payout, reserve release, closure
		product.Date(2027, 3, 16): 0, // closed
	}
	for day := product.Date(2027, 1, 1); !day.After(product.Date(2027, 3, 16)); day = day.AddDate(0, 0, 1) {
		switch day {
		case product.Date(2027, 2, 10):
			e.fund(e.accountID(sav), 500_000) // earns from the 11th
		case product.Date(2027, 2, 20):
			e.transfer(e.accountID(sav), current.String(), 300_000) // stops earning from the 21st
		case product.Date(2027, 3, 2):
			if err := book.SetWakalaMonth(product.WakalaMonth{Month: "2027-02", ExpectedRate: "0.0325",
				PublishedOn: "2027-01-20", PoolReturn: "0.025"}); err != nil {
				t.Fatal(err)
			}
		}
		rep, err := eng.RunDay(e.ctx, day)
		if err != nil {
			t.Fatalf("%s: %v", day.Format(time.DateOnly), err)
		}
		want, ok := wantPosted[day]
		if !ok {
			want = 1 // the day's accrual
		}
		if rep.Posted != want {
			t.Fatalf("%s: posted %d, want %d", day.Format(time.DateOnly), rep.Posted, want)
		}
		if again, err := eng.RunDay(e.ctx, day); err != nil || again.Posted != 0 {
			t.Fatalf("%s rerun: posted %d, err %v; want nothing new", day.Format(time.DateOnly), again.Posted, err)
		}
		switch day {
		case product.Date(2027, 1, 31):
			// E = 2,760; actual at 4% = 3,397.26 -> 3,397; excess 637:
			// PER 191.1 -> 191, IRR 63.7 -> 64, incentive 382 (not posted).
			for code, w := range map[string]int64{sav: 1_002_760, pay: 0, per: 191, irr: 64,
				"expense:profit:wakala:AED": 2760 + 255} {
				if got := e.balance(code); got != w {
					t.Errorf("31 Jan %s = %d, want %d", code, got, w)
				}
			}
		case product.Date(2027, 2, 28):
			// 34,677,280 balance-days x 0.0325 / 365 = 3,087.70 -> 3,088.
			if got := e.balance(pay); got != 3088 {
				t.Errorf("28 Feb payable %d, want 3088 (waiting for the pool return)", got)
			}
		case product.Date(2027, 3, 2):
			// Actual at 2.5% = 2,375.16 -> 2,375; shortfall 713; PER draw 191;
			// customer 2,566; 522 reversed from the payable.
			if got := e.keyAmount(k("payout:2027-02")); got != 2566 {
				t.Errorf("February payout %d, want 2566", got)
			}
			if got := e.keyAmount(k("true_up:2027-02")); got != 713 {
				t.Errorf("February true-up credit %d, want 713", got)
			}
			for code, w := range map[string]int64{per: 0, irr: 64} {
				if got := e.balance(code); got != w {
					t.Errorf("2 Mar %s = %d, want %d", code, got, w)
				}
			}
		}
		e.closeDay()
	}

	// March, 1-15 at 3%: (1,202,760 x 2 + 1,205,326 x 13) x 0.03 / 365 =
	// 1,485.60 -> 1,486. Closure pays 1,205,326 + 1,486 + IRR 64.
	if got := e.keyAmount(k("payout:2027-03")); got != 1486 {
		t.Errorf("March pro-rata payout %d, want 1486", got)
	}
	if got := e.keyAmount(k("closure")); got != 1_206_876 {
		t.Errorf("closure %d, want 1,206,876", got)
	}
	for code, w := range map[string]int64{
		sav: 0, pay: 0, per: 0, irr: 0,
		"cust:" + cust.String() + ":AED": 300_000 + 1_206_876,
		// 3,015 + 2,375 + 1,486: everything the customer received as profit
		// (2,760 + 2,566 + 1,486 + 64).
		"expense:profit:wakala:AED": 6876,
	} {
		if got := e.balance(code); got != w {
			t.Errorf("%s = %d, want %d", code, got, w)
		}
	}
	e.verifyLedger()
}

func murabahaContract(cust, current uuid.UUID) product.Contract {
	return product.Contract{ID: uuid.New(), Product: product.MurabahaCode, CustomerID: cust, Currency: money.Currency("AED"),
		Murabaha: &product.MurabahaTerms{CustomerAccountID: current, CostMinor: 1_200_000, ProfitMinor: 60_000,
			Instalments: 6, FirstDue: "2027-01-31", LateChargeMinor: 10_000}}
}

// runDays closes every day from first to last and runs the engine on the
// days in run (each twice: the rerun must post nothing). before is called
// before a day's run; after, after it.
func (e *env) runDays(eng *product.Engine, first, last time.Time, run map[time.Time]bool, before, after func(time.Time)) {
	e.t.Helper()
	for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
		if before != nil {
			before(day)
		}
		if run[day] {
			if _, err := eng.RunDay(e.ctx, day); err != nil {
				e.t.Fatalf("%s: %v", day.Format(time.DateOnly), err)
			}
			if again, err := eng.RunDay(e.ctx, day); err != nil || again.Posted != 0 {
				e.t.Fatalf("%s rerun: posted %d, err %v", day.Format(time.DateOnly), again.Posted, err)
			}
			if after != nil {
				after(day)
			}
		}
		e.closeDay()
	}
}

// TestMurabahaEarlySettlement: instalments 1 and 2 paid, early settlement
// asked for on 15 March with a 50% rebate on the unearned profit. The
// money is short on the 15th, so the settlement goes through on the 16th.
func TestMurabahaEarlySettlement(t *testing.T) {
	e := newEnv(t, product.Date(2027, 1, 1))
	cust := uuid.New()
	current := e.currentAccount(cust)
	c := murabahaContract(cust, current)
	c.Murabaha.SettleOn, c.Murabaha.SettlementRebate = "2027-03-15", "0.5"
	book := &product.MemoryBook{}
	book.Add(c)
	eng := e.engine(e.product, book)
	asset, recv, deferred := product.MurabahaAccountCodes(c)
	e.fund(current.String(), 420_000)

	run := map[time.Time]bool{}
	for _, d := range []time.Time{product.Date(2027, 1, 1), product.Date(2027, 1, 31), product.Date(2027, 2, 28),
		product.Date(2027, 3, 15), product.Date(2027, 3, 16), product.Date(2027, 3, 31), product.Date(2027, 6, 30)} {
		run[d] = true
	}
	// Unearned on 15/16 March: instalments 3-6, 11,454 + 8,651 + 5,807 +
	// 2,924 = 28,836; rebate 50% = 14,418. Outstanding 840,000, so the
	// customer pays 825,582.
	e.runDays(eng, product.Date(2027, 1, 1), product.Date(2027, 6, 30), run,
		func(d time.Time) {
			switch d {
			case product.Date(2027, 3, 15):
				e.fund(current.String(), 800_000)
			case product.Date(2027, 3, 16):
				e.fund(current.String(), 25_582)
			}
		},
		func(d time.Time) {
			if d.Equal(product.Date(2027, 3, 15)) && e.balance(recv) != 840_000 {
				t.Errorf("15 Mar: settled without the money; receivable %d", e.balance(recv))
			}
		})

	if got := e.keyAmount("murabaha:" + c.ID.String() + ":settlement:2027-03-16"); got != 840_000 {
		t.Errorf("settlement credit to the receivable %d, want 840,000 (825,582 paid + 14,418 rebate)", got)
	}
	for code, w := range map[string]int64{
		asset: 0, recv: 0, deferred: 0,
		"income:profit:murabaha:AED":     60_000 - 14_418, // profit less the rebate
		"suspense:charity:AED":           0,
		"cust:" + cust.String() + ":AED": 0,
	} {
		if got := e.balance(code); got != w {
			t.Errorf("%s = %d, want %d", code, got, w)
		}
	}
	if n := e.count(`SELECT count(*) FROM ledger.transactions WHERE code = 'murabaha_early_settlement'`); n != 1 {
		t.Errorf("%d settlements, want 1", n)
	}
	// purchase, sale, instalments 1-2, releases 1-2, settlement, final release.
	if n := e.count(`SELECT count(*) FROM ledger.transactions WHERE idempotency_key LIKE $1`, "murabaha:"+c.ID.String()+":%"); n != 8 {
		t.Errorf("%d Murabaha transactions, want 8", n)
	}
	e.verifyLedger()
}

// TestMurabahaNonPerforming: instalment 1 paid, then nothing until 10 May.
// With 30 days to non-performing, instalment 2 (due 28 Feb) makes the
// contract non-performing from 31 March: the profit of instalments 3 and 4
// is suspended, then released when the arrears and their late charges are
// paid on 10 May.
func TestMurabahaNonPerforming(t *testing.T) {
	e := newEnv(t, product.Date(2027, 1, 1))
	cust := uuid.New()
	current := e.currentAccount(cust)
	c := murabahaContract(cust, current)
	book := &product.MemoryBook{}
	book.Add(c)
	eng := e.engine(e.product, book, product.WakalaSavingsV1(book), &product.Murabaha{GraceDays: 7, NonPerformingDays: 30})
	asset, recv, deferred := product.MurabahaAccountCodes(c)
	income := "income:profit:murabaha:AED"
	e.fund(current.String(), 210_000)

	sched, err := product.MurabahaV1().Schedule(c)
	if err != nil {
		t.Fatal(err)
	}
	run := map[time.Time]bool{product.Date(2027, 1, 1): true, product.Date(2027, 3, 30): true,
		product.Date(2027, 5, 9): true, product.Date(2027, 5, 10): true, product.Date(2027, 5, 20): true}
	for _, in := range sched.Instalments {
		run[in.Due], run[in.Due.AddDate(0, 0, 1)] = true, true
	}
	e.runDays(eng, product.Date(2027, 1, 1), product.Date(2027, 6, 30), run,
		func(d time.Time) {
			switch d {
			case product.Date(2027, 5, 10):
				e.fund(current.String(), 3*210_000+3*10_000) // instalments 2-4 and three late charges
			case product.Date(2027, 5, 20):
				e.fund(current.String(), 2*210_000)
			}
		},
		func(d time.Time) {
			check := func(code string, w int64) {
				if got := e.balance(code); got != w {
					t.Errorf("%s: %s = %d, want %d", d.Format(time.DateOnly), code, got, w)
				}
			}
			switch d {
			case product.Date(2027, 3, 30), product.Date(2027, 4, 30), product.Date(2027, 5, 9):
				// Released: 1 and 2 (16,945 + 14,219; 2 was due while
				// performing). Suspended from 31 March: 3 (11,454) and 4 (8,651).
				check(income, 31_164)
				check(deferred, 28_836)
			case product.Date(2027, 5, 10):
				check(income, 31_164+20_105) // cured: the suspended profit caught up
				check("suspense:charity:AED", 30_000)
			}
		})

	for code, w := range map[string]int64{
		asset: 0, recv: 0, deferred: 0,
		income:                           60_000,
		"suspense:charity:AED":           30_000,
		"cust:" + cust.String() + ":AED": 0,
	} {
		if got := e.balance(code); got != w {
			t.Errorf("%s = %d, want %d", code, got, w)
		}
	}
	e.verifyLedger()
}
