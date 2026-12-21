package product

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// WakalaCode is the Wakala savings product code.
const WakalaCode = "wakala_savings"

// txnProfitAccrual is the ledger transaction code the product service may
// post on customer and expense accounts (migration 00001).
const txnProfitAccrual = "profit_accrual"

// Wakala is Wakala savings: the customer appoints the bank as agent
// (wakeel) to invest the deposit; the bank accrues the expected profit
// daily to a per-account profit payable and pays it into the savings
// account on the last day of each month. v1 pays the expected profit only
// (no actual-profit true-up, no incentive or reserve); see the design note.
type Wakala struct {
	// ExpectedProfitRate is the annual expected profit rate.
	ExpectedProfitRate money.Rate
	Convention         money.Convention
	Rounding           money.RoundingMode
}

// WakalaSavingsV1 is the product as offered: 3.25% p.a. expected profit,
// Actual/365 Fixed, half-even posting (docs/design/day-count-and-rounding.md).
func WakalaSavingsV1() *Wakala {
	r, err := money.ParseRate("0.0325")
	if err != nil {
		panic(err) // a constant
	}
	return &Wakala{ExpectedProfitRate: r, Convention: money.Actual365Fixed, Rounding: money.HalfEven}
}

// Code implements Product.
func (w *Wakala) Code() string { return WakalaCode }

// Validate implements Product.
func (w *Wakala) Validate(c Contract) error {
	if c.Murabaha != nil {
		return fmt.Errorf("%w: a Wakala contract has no Murabaha terms", ErrInvalidContract)
	}
	return nil
}

// WakalaAccountCodes are the ledger codes of a Wakala contract's savings
// account and its profit payable.
func WakalaAccountCodes(c Contract) (savings, payable string) {
	savings = "cust:" + c.CustomerID.String() + ":wakala:" + c.ID.String()
	return savings, savings + ":profit_payable"
}

// accounts opens (or finds) the savings account and the profit payable.
// Both are customer liabilities that may not go below zero, so the ledger
// itself refuses a payout larger than what was accrued.
func (w *Wakala) accounts(ctx context.Context, r *Run, c Contract) (savings, payable uuid.UUID, err error) {
	sc, pc := WakalaAccountCodes(c)
	open := func(code string) (uuid.UUID, error) {
		return r.Ledger.OpenAccount(ctx, &ledgerv1.OpenAccountRequest{
			Code: code, Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: string(c.Currency),
			CustomerId: c.CustomerID.String(), ProductCode: WakalaCode,
			BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS,
		})
	}
	if savings, err = open(sc); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if payable, err = open(pc); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	return savings, payable, nil
}

// SetUp implements Product.
func (w *Wakala) SetUp(ctx context.Context, r *Run, c Contract) error {
	_, _, err := w.accounts(ctx, r, c)
	return err
}

// DayAccrual is one day's posting of expected profit.
type DayAccrual struct {
	Date           time.Time
	OpeningBalance int64 // minor units; the balance the day accrues on
	Amount         money.Amount
}

// MonthAccruals computes the daily expected-profit postings of one calendar
// month, for the days from the first of the month up to and including
// upTo (capped at month end). Each day accrues on its opening balance, the
// sum of the savings account's settled entries dated before that day, so a
// deposit earns from the day after it is booked. The month's exact
// accruals go through one money.AccrualLedger, so the sub-fil remainder is
// carried day to day and the month's postings sum to the month's exact
// total rounded once. The carry starts again each month: the month is the
// payout period.
func (w *Wakala) MonthAccruals(entries []ledgerclient.Entry, cur money.Currency, month, upTo time.Time) ([]DayAccrual, error) {
	start, end := monthStart(month), monthEnd(month)
	if upTo.Before(end) {
		end = civil(upTo)
	}
	l, err := money.NewAccrualLedger(cur, w.Rounding)
	if err != nil {
		return nil, err
	}
	var out []DayAccrual
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		bal := openingBalance(entries, d)
		if bal < 0 {
			return nil, fmt.Errorf("product: negative savings balance %d on %s", bal, d.Format(time.DateOnly))
		}
		acc, err := money.Accrue(money.Amount{Minor: bal, Currency: cur}, w.ExpectedProfitRate, d, d.AddDate(0, 0, 1), w.Convention)
		if err != nil {
			return nil, err
		}
		amt, err := l.Add(acc)
		if err != nil {
			return nil, err
		}
		out = append(out, DayAccrual{Date: d, OpeningBalance: bal, Amount: amt})
	}
	return out, nil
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

// EndOfDay implements Product. For the previous and the current month it
// (re)posts each day's accrual up to the run date, and pays out a month
// whose last day has been reached. Already posted keys replay, so this is
// both the daily run and its catch-up. It then checks the profit payable
// holds exactly the current month's accruals not yet paid.
func (w *Wakala) EndOfDay(ctx context.Context, r *Run, c Contract) error {
	savings, payable, err := w.accounts(ctx, r, c)
	if err != nil {
		return err
	}
	bank, err := r.Bank(ctx, c.Currency)
	if err != nil {
		return err
	}
	entries, err := r.Ledger.ListAllEntries(ctx, savings)
	if err != nil {
		return err
	}
	var outstanding int64
	for _, month := range []time.Time{monthStart(r.Date).AddDate(0, -1, 0), monthStart(r.Date)} {
		days, err := w.MonthAccruals(entries, c.Currency, month, r.Date)
		if err != nil {
			return err
		}
		var total int64
		for _, d := range days {
			total += d.Amount.Minor
			if d.Amount.Minor == 0 {
				continue
			}
			if _, err := r.Post(ctx, &ledgerv1.PostRequest{
				IdempotencyKey: key(WakalaCode, c.ID, "accrual", d.Date.Format(time.DateOnly)),
				Code:           txnProfitAccrual,
				Entries: []*ledgerv1.Entry{
					leg(bank.WakalaProfitExpense, debit, d.Amount.Minor, c.Currency),
					leg(payable, credit, d.Amount.Minor, c.Currency),
				},
				Description: "Wakala expected profit accrual " + d.Date.Format(time.DateOnly),
				ExternalRef: c.ID.String(),
			}); err != nil {
				return err
			}
		}
		if r.Date.Before(monthEnd(month)) {
			outstanding = total
			continue
		}
		if total == 0 {
			continue
		}
		if _, err := r.Post(ctx, &ledgerv1.PostRequest{
			IdempotencyKey: key(WakalaCode, c.ID, "payout", month.Format("2006-01")),
			Code:           txnProfitAccrual,
			Entries: []*ledgerv1.Entry{
				leg(payable, debit, total, c.Currency),
				leg(savings, credit, total, c.Currency),
			},
			Description: "Wakala expected profit " + month.Format("January 2006"),
			ExternalRef: c.ID.String(),
		}); err != nil {
			return err
		}
	}
	got, err := r.balance(ctx, payable)
	if err != nil {
		return err
	}
	if got != outstanding {
		return fmt.Errorf("%w: Wakala %s profit payable is %d, expected %d", ErrReconcile, c.ID, got, outstanding)
	}
	return nil
}
