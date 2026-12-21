package product

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// WakalaCode is the Wakala savings product code.
const WakalaCode = "wakala_savings"

// Ledger transaction codes Wakala posts. profit_accrual (migration 00001)
// may touch customer and expense accounts: accruals, the month-end true-up
// (the reserves are per-contract customer accounts) and payouts.
// wakala_closure (migration 00004) may touch customer accounts only: on
// early closure, the reserves to savings and savings to the current
// account.
const (
	txnProfitAccrual = "profit_accrual"
	txnWakalaClosure = "wakala_closure"
)

const monthLayout = "2006-01"

// ErrRates means a Wakala month's rates are missing, malformed, published
// too late, or changed after publication.
var ErrRates = errors.New("product: Wakala rates")

// WakalaMonth is what the bank publishes for one calendar month of the
// Wakala pool: the expected profit rate, before the month starts, and the
// pool return actually earned for depositors, declared once the month's
// results are known. Rates are annual decimal fractions ("0.0325").
type WakalaMonth struct {
	Month        string `json:"month"`         // YYYY-MM
	ExpectedRate string `json:"expected_rate"` // accrued daily during the month
	PublishedOn  string `json:"published_on"`  // YYYY-MM-DD, before the first of Month
	// PoolReturn is the annual rate the pool actually earned for depositors
	// in the month. Empty until declared; the month's true-up and payout
	// wait for it. A loss (negative return) is not representable: a capital
	// loss needs a decision on the agent's negligence, which is not built.
	PoolReturn string `json:"pool_return,omitempty"`
}

type wakalaRates struct {
	expected money.Rate
	pool     *money.Rate
}

func (m WakalaMonth) parse() (wakalaRates, error) {
	month, err := time.Parse(monthLayout, m.Month)
	if err != nil {
		return wakalaRates{}, fmt.Errorf("%w: month %q: want YYYY-MM", ErrRates, m.Month)
	}
	var r wakalaRates
	if r.expected, err = money.ParseRate(m.ExpectedRate); err != nil {
		return wakalaRates{}, fmt.Errorf("%w: %s expected_rate %q: %w", ErrRates, m.Month, m.ExpectedRate, err)
	}
	pub, err := ParseDate(m.PublishedOn)
	if err != nil {
		return wakalaRates{}, fmt.Errorf("%w: %s published_on: %w", ErrRates, m.Month, err)
	}
	if !pub.Before(month) {
		return wakalaRates{}, fmt.Errorf("%w: %s expected rate published on %s, not in advance of the month",
			ErrRates, m.Month, m.PublishedOn)
	}
	if m.PoolReturn != "" {
		p, err := money.ParseRate(m.PoolReturn)
		if err != nil {
			return wakalaRates{}, fmt.Errorf("%w: %s pool_return %q: %w", ErrRates, m.Month, m.PoolReturn, err)
		}
		r.pool = &p
	}
	return r, nil
}

// WakalaRates gives the rates published for a month (its first day).
// MemoryBook implements it.
type WakalaRates interface {
	WakalaMonth(month time.Time) (WakalaMonth, bool)
}

// Wakala is Wakala savings: the customer appoints the bank as agent
// (wakeel) to invest the deposit in the Wakala pool for an expected profit
// rate published in advance each month. The bank accrues the expected
// profit daily to a per-contract profit payable. At month end, once the
// pool return is declared, the month is trued up: an excess over the
// expected profit is partly appropriated to the contract's profit
// equalisation reserve (PER) and investment risk reserve (IRR) and the rest
// is the bank's agency incentive; a shortfall is made good from the PER as
// far as it goes, and otherwise the customer receives the actual profit.
// The month's profit is then paid into savings. See
// docs/design/product-engine.md for the simplifications.
type Wakala struct {
	Rates WakalaRates
	// PERShare and IRRShare are the parts of an excess over the expected
	// profit appropriated to the reserves. The rest of the excess is the
	// bank's incentive. PERShare + IRRShare <= 1.
	PERShare, IRRShare money.Rate
	Convention         money.Convention
	Rounding           money.RoundingMode
}

// WakalaSavingsV1 is the product as offered: rates published monthly in
// rates, Actual/365 Fixed, half-even posting
// (docs/design/day-count-and-rounding.md), 30% of any excess to the PER and
// 10% to the IRR.
func WakalaSavingsV1(rates WakalaRates) *Wakala {
	per, err1 := money.NewRate(30, 100)
	irr, err2 := money.NewRate(10, 100)
	if err := errors.Join(err1, err2); err != nil {
		panic(err) // constants
	}
	return &Wakala{Rates: rates, PERShare: per, IRRShare: irr, Convention: money.Actual365Fixed, Rounding: money.HalfEven}
}

// Code implements Product.
func (w *Wakala) Code() string { return WakalaCode }

// Validate implements Product.
func (w *Wakala) Validate(c Contract) error {
	if w.Rates == nil {
		return fmt.Errorf("%w: the Wakala product has no rate source", ErrRates)
	}
	if new(big.Rat).Add(w.PERShare.Rat(), w.IRRShare.Rat()).Cmp(big.NewRat(1, 1)) > 0 {
		return fmt.Errorf("%w: reserve shares add up to more than 1", ErrRates)
	}
	if c.Murabaha != nil {
		return fmt.Errorf("%w: a Wakala contract has no Murabaha terms", ErrInvalidContract)
	}
	if t := c.Wakala; t != nil && t.CloseOn != "" {
		if _, err := ParseDate(t.CloseOn); err != nil {
			return fmt.Errorf("%w: close_on: %w", ErrInvalidContract, err)
		}
		if t.CustomerAccountID == uuid.Nil {
			return fmt.Errorf("%w: closing needs customer_account_id", ErrInvalidContract)
		}
	}
	return nil
}

// closeOn is the early-closure date, if any.
func (c Contract) closeOn() (time.Time, bool) {
	if c.Wakala == nil || c.Wakala.CloseOn == "" {
		return time.Time{}, false
	}
	d, err := ParseDate(c.Wakala.CloseOn)
	return d, err == nil
}

// WakalaAccountCodes are the ledger codes of a Wakala contract's savings
// account and its profit payable.
func WakalaAccountCodes(c Contract) (savings, payable string) {
	savings = "cust:" + c.CustomerID.String() + ":wakala:" + c.ID.String()
	return savings, savings + ":profit_payable"
}

// WakalaReserveCodes are the ledger codes of a contract's profit
// equalisation reserve and investment risk reserve.
func WakalaReserveCodes(c Contract) (per, irr string) {
	s, _ := WakalaAccountCodes(c)
	return s + ":per", s + ":irr"
}

type wakalaAccounts struct {
	savings, payable, per, irr uuid.UUID
}

// accounts opens (or finds) the contract's accounts. All are customer
// liabilities that may not go below zero, so the ledger itself refuses a
// payout larger than what was accrued, or a reserve draw larger than the
// reserve.
func (w *Wakala) accounts(ctx context.Context, r *Run, c Contract) (wakalaAccounts, error) {
	sc, pc := WakalaAccountCodes(c)
	perc, irrc := WakalaReserveCodes(c)
	var a wakalaAccounts
	var err error
	open := func(code string) uuid.UUID {
		if err != nil {
			return uuid.Nil
		}
		var id uuid.UUID
		id, err = r.Ledger.OpenAccount(ctx, &ledgerv1.OpenAccountRequest{
			Code: code, Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: string(c.Currency),
			CustomerId: c.CustomerID.String(), ProductCode: WakalaCode,
			BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS,
		})
		return id
	}
	a.savings, a.payable, a.per, a.irr = open(sc), open(pc), open(perc), open(irrc)
	return a, err
}

// SetUp implements Product.
func (w *Wakala) SetUp(ctx context.Context, r *Run, c Contract) error {
	_, err := w.accounts(ctx, r, c)
	return err
}

// DayAccrual is one day's posting of expected profit.
type DayAccrual struct {
	Date           time.Time
	OpeningBalance int64 // minor units; the balance the day accrues on
	Amount         money.Amount
}

// monthDays returns the opening balance of each day of month up to and
// including upTo (capped at month end), and whether any is above zero.
func monthDays(entries []ledgerclient.Entry, month, upTo time.Time) (days []time.Time, bals []int64, active bool, err error) {
	start, end := monthStart(month), monthEnd(month)
	if upTo.Before(end) {
		end = civil(upTo)
	}
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		bal := openingBalance(entries, d)
		if bal < 0 {
			return nil, nil, false, fmt.Errorf("product: negative savings balance %d on %s", bal, d.Format(time.DateOnly))
		}
		days, bals = append(days, d), append(bals, bal)
		active = active || bal > 0
	}
	return days, bals, active, nil
}

func (w *Wakala) rates(month time.Time) (wakalaRates, error) {
	m, ok := w.Rates.WakalaMonth(monthStart(month))
	if !ok {
		return wakalaRates{}, fmt.Errorf("%w: no expected rate published for %s", ErrRates, month.Format(monthLayout))
	}
	if m.Month != month.Format(monthLayout) {
		return wakalaRates{}, fmt.Errorf("%w: rate source returned %s for %s", ErrRates, m.Month, month.Format(monthLayout))
	}
	return m.parse()
}

// MonthAccruals computes the daily expected-profit postings of one calendar
// month, for the days from the first of the month up to and including
// upTo (capped at month end), at the expected rate published for the
// month. Each day accrues on its opening balance, the sum of the savings
// account's settled entries dated before that day, so a deposit earns from
// the day after it is booked and a withdrawal stops earning the day after.
// The month's exact accruals go through one money.AccrualLedger, so the
// sub-fil remainder is carried day to day and the month's postings sum to
// the month's exact total rounded once. The carry starts again each month:
// the month is the payout period. A month with no balance needs no rate.
func (w *Wakala) MonthAccruals(entries []ledgerclient.Entry, cur money.Currency, month, upTo time.Time) ([]DayAccrual, error) {
	days, bals, active, err := monthDays(entries, month, upTo)
	if err != nil {
		return nil, err
	}
	rate, err := money.NewRate(0, 1)
	if err != nil {
		return nil, err
	}
	if active {
		rs, err := w.rates(month)
		if err != nil {
			return nil, err
		}
		rate = rs.expected
	}
	l, err := money.NewAccrualLedger(cur, w.Rounding)
	if err != nil {
		return nil, err
	}
	out := make([]DayAccrual, 0, len(days))
	for i, d := range days {
		acc, err := money.Accrue(money.Amount{Minor: bals[i], Currency: cur}, rate, d, d.AddDate(0, 0, 1), w.Convention)
		if err != nil {
			return nil, err
		}
		amt, err := l.Add(acc)
		if err != nil {
			return nil, err
		}
		out = append(out, DayAccrual{Date: d, OpeningBalance: bals[i], Amount: amt})
	}
	return out, nil
}

// actualProfit is the month's profit at the declared pool return on the
// same daily opening balances, exact and rounded once.
func (w *Wakala) actualProfit(entries []ledgerclient.Entry, cur money.Currency, month time.Time, pool money.Rate) (int64, error) {
	days, bals, _, err := monthDays(entries, month, monthEnd(month))
	if err != nil {
		return 0, err
	}
	total := money.Accrual{}
	for i, d := range days {
		acc, err := money.Accrue(money.Amount{Minor: bals[i], Currency: cur}, pool, d, d.AddDate(0, 0, 1), w.Convention)
		if err != nil {
			return 0, err
		}
		if i == 0 {
			total = acc
		} else if total, err = total.Add(acc); err != nil {
			return 0, err
		}
	}
	a, err := total.Round(w.Rounding)
	return a.Minor, err
}

// openingBalance is the credit-normal balance from entries dated before d.
func openingBalance(entries []ledgerclient.Entry, d time.Time) int64 {
	var b int64
	for _, e := range entries {
		if !e.EffectiveDate.Before(d) {
			continue
		}
		if e.Side == credit {
			b += e.Amount
		} else {
			b -= e.Amount
		}
	}
	return b
}

// TrueUp is a month's settlement of expected against actual profit, in
// minor units.
type TrueUp struct {
	Expected int64 // accrued during the month at the expected rate
	Actual   int64 // earned at the declared pool return
	// Excess over the expected profit, split three ways.
	ToPER, ToIRR, Incentive int64
	// Shortfall below the expected profit, and the part the PER made good.
	Shortfall, FromPER int64
	// Customer is the month's profit paid into savings: Expected when the
	// pool earned at least that, otherwise Actual + FromPER.
	Customer int64
}

// TrueUp settles a month: expected profit accrued, actual profit earned,
// and the contract's PER balance before the month's true-up. An excess X =
// actual - expected goes round(X x PERShare) to the PER, round(X x
// IRRShare) to the IRR (reduced so the two never exceed X) and the rest to
// the bank as its incentive; the customer gets the expected profit. A
// shortfall S = expected - actual is made good from the PER, D = min(S,
// PER); the customer gets actual + D, never less than the actual profit and
// never less than zero. The IRR is never drawn: it absorbs capital losses,
// which are not modelled.
func (w *Wakala) TrueUp(expected, actual, per int64) (TrueUp, error) {
	if expected < 0 || actual < 0 || per < 0 {
		return TrueUp{}, fmt.Errorf("product: true-up of negative amounts (%d, %d, %d)", expected, actual, per)
	}
	t := TrueUp{Expected: expected, Actual: actual}
	if actual >= expected {
		x := actual - expected
		share := func(r money.Rate) (int64, error) {
			return money.Round(new(big.Rat).Mul(big.NewRat(x, 1), r.Rat()), w.Rounding)
		}
		var err error
		if t.ToPER, err = share(w.PERShare); err != nil {
			return TrueUp{}, err
		}
		if t.ToIRR, err = share(w.IRRShare); err != nil {
			return TrueUp{}, err
		}
		if t.ToPER > x {
			t.ToPER = x
		}
		if t.ToPER+t.ToIRR > x {
			t.ToIRR = x - t.ToPER
		}
		t.Incentive = x - t.ToPER - t.ToIRR
		t.Customer = expected
		return t, nil
	}
	t.Shortfall = expected - actual
	t.FromPER = min(t.Shortfall, per)
	t.Customer = actual + t.FromPER
	return t, nil
}

// WakalaMonthPlan is what a run posts for one month of a contract.
type WakalaMonthPlan struct {
	Month    time.Time
	Days     []DayAccrual
	Expected int64
	// TrueUp is set when the month is settled against its pool return.
	TrueUp *TrueUp
	// Payout is the profit paid into savings in this run; zero while the
	// month is open or waits for its pool return.
	Payout int64
}

// WakalaPlan is a contract's run, computed from the savings account's
// history only.
type WakalaPlan struct {
	// Months the run posts: the month before the horizon and the horizon's.
	Months []WakalaMonthPlan
	// Outstanding is the profit payable after the run: accrued, not paid.
	Outstanding int64
	// PER and IRR are the reserve balances after the run's true-ups,
	// recomputed from the contract's first month.
	PER, IRR int64
}

// Plan computes a contract's postings up to horizon (the run date, or the
// closure date) from the savings account's entries. It recomputes every
// month from the first entry, so the reserve balance a month draws on
// depends only on earlier months and never on when the true-up is posted;
// only the last two months are posted (earlier ones replay nothing, and the
// reconcile checks them). A month ended before horizon is settled once its
// pool return is declared; until then its accruals stay in the payable. On
// closure (closing), the closure month and an ended month still waiting for
// its pool return are paid at the expected profit, pro rata, with no
// true-up.
func (w *Wakala) Plan(entries []ledgerclient.Entry, cur money.Currency, horizon time.Time, closing bool) (WakalaPlan, error) {
	horizon = civil(horizon)
	last := monthStart(horizon)
	first := last
	if len(entries) > 0 && monthStart(entries[0].EffectiveDate).Before(first) {
		first = monthStart(entries[0].EffectiveDate)
	}
	postFrom := last.AddDate(0, -1, 0)
	var p WakalaPlan
	for m := first; !m.After(last); m = m.AddDate(0, 1, 0) {
		days, err := w.MonthAccruals(entries, cur, m, horizon)
		if err != nil {
			return WakalaPlan{}, err
		}
		mp := WakalaMonthPlan{Month: m, Days: days}
		active := false
		for _, d := range days {
			mp.Expected += d.Amount.Minor
			active = active || d.OpeningBalance > 0
		}
		posting := !m.Before(postFrom)
		switch {
		case closing && m.Equal(last):
			mp.Payout = mp.Expected
		case horizon.Before(monthEnd(m)):
			p.Outstanding += mp.Expected
		case !active:
		default:
			rs, err := w.rates(m)
			if err != nil {
				return WakalaPlan{}, err
			}
			if rs.pool == nil {
				switch {
				case posting && closing:
					mp.Payout = mp.Expected
				case posting:
					p.Outstanding += mp.Expected
				default:
					return WakalaPlan{}, fmt.Errorf("%w: %s ended and its pool return was never declared", ErrRates, m.Format(monthLayout))
				}
				break
			}
			actual, err := w.actualProfit(entries, cur, m, *rs.pool)
			if err != nil {
				return WakalaPlan{}, err
			}
			tu, err := w.TrueUp(mp.Expected, actual, p.PER)
			if err != nil {
				return WakalaPlan{}, err
			}
			p.PER += tu.ToPER - tu.FromPER
			p.IRR += tu.ToIRR
			mp.TrueUp, mp.Payout = &tu, tu.Customer
		}
		if posting {
			p.Months = append(p.Months, mp)
		}
	}
	return p, nil
}

// EndOfDay implements Product. It plans the contract up to the run date
// and posts the last two months: each day's accrual, a settled month's
// true-up and its payout. Already posted keys replay, so this is both the
// daily run and its catch-up. On or after the closure date it plans up to
// the closure date instead, pays the reserves into savings and the savings
// into the customer's current account, after which the contract is done.
// Finally it checks the payable and both reserves against the plan.
func (w *Wakala) EndOfDay(ctx context.Context, r *Run, c Contract) error {
	a, err := w.accounts(ctx, r, c)
	if err != nil {
		return err
	}
	horizon := r.Date
	closeOn, closing := c.closeOn()
	if closing && !r.Date.Before(closeOn) {
		horizon = closeOn
		done := true
		for _, id := range []uuid.UUID{a.savings, a.payable, a.per, a.irr} {
			b, err := r.balance(ctx, id)
			if err != nil {
				return err
			}
			done = done && b == 0
		}
		if done {
			return nil // closed: every account is at zero
		}
	} else {
		closing = false
	}
	bank, err := r.Bank(ctx, c.Currency)
	if err != nil {
		return err
	}
	entries, err := r.Ledger.ListAllEntries(ctx, a.savings)
	if err != nil {
		return err
	}
	plan, err := w.Plan(entries, c.Currency, horizon, closing)
	if err != nil {
		return err
	}
	cur := c.Currency
	post := func(k, code, desc string, legs ...*ledgerv1.Entry) error {
		var nz []*ledgerv1.Entry
		for _, l := range legs {
			if l.GetAmountMinor() != 0 {
				nz = append(nz, l)
			}
		}
		if len(nz) == 0 {
			return nil
		}
		_, err := r.Post(ctx, &ledgerv1.PostRequest{
			IdempotencyKey: key(WakalaCode, c.ID, k), Code: code, Entries: nz,
			Description: desc, ExternalRef: c.ID.String(),
		})
		return err
	}
	for _, m := range plan.Months {
		for _, d := range m.Days {
			day := d.Date.Format(time.DateOnly)
			if err := post("accrual:"+day, txnProfitAccrual, "Wakala expected profit accrual "+day,
				leg(bank.WakalaProfitExpense, debit, d.Amount.Minor, cur),
				leg(a.payable, credit, d.Amount.Minor, cur)); err != nil {
				return err
			}
		}
		mon := m.Month.Format(monthLayout)
		if tu := m.TrueUp; tu != nil {
			if err := post("true_up:"+mon, txnProfitAccrual, "Wakala true-up "+m.Month.Format("January 2006"),
				// Excess: appropriated to the reserves.
				leg(bank.WakalaProfitExpense, debit, tu.ToPER+tu.ToIRR, cur),
				leg(a.per, credit, tu.ToPER, cur),
				leg(a.irr, credit, tu.ToIRR, cur),
				// Shortfall: the unfunded part is reversed, the PER makes good
				// the rest.
				leg(a.payable, debit, tu.Shortfall-tu.FromPER, cur),
				leg(a.per, debit, tu.FromPER, cur),
				leg(bank.WakalaProfitExpense, credit, tu.Shortfall, cur)); err != nil {
				return err
			}
		}
		if err := post("payout:"+mon, txnProfitAccrual, "Wakala profit "+m.Month.Format("January 2006"),
			leg(a.payable, debit, m.Payout, cur),
			leg(a.savings, credit, m.Payout, cur)); err != nil {
			return err
		}
	}
	want := map[uuid.UUID]int64{a.payable: plan.Outstanding, a.per: plan.PER, a.irr: plan.IRR}
	if closing {
		if err := post("reserve_release", txnWakalaClosure, "Wakala reserves paid on closure",
			leg(a.per, debit, plan.PER, cur), leg(a.irr, debit, plan.IRR, cur),
			leg(a.savings, credit, plan.PER+plan.IRR, cur)); err != nil {
			return err
		}
		bal, err := r.balance(ctx, a.savings)
		if err != nil {
			return err
		}
		if err := post("closure", txnWakalaClosure, "Wakala early closure "+closeOn.Format(time.DateOnly),
			leg(a.savings, debit, bal, cur), leg(c.Wakala.CustomerAccountID, credit, bal, cur)); err != nil {
			return err
		}
		want = map[uuid.UUID]int64{a.savings: 0, a.payable: 0, a.per: 0, a.irr: 0}
	}
	for id, w := range want {
		got, err := r.balance(ctx, id)
		if err != nil {
			return err
		}
		if got != w {
			return fmt.Errorf("%w: Wakala %s account %s is %d, expected %d", ErrReconcile, c.ID, id, got, w)
		}
	}
	return nil
}
