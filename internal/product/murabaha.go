package product

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/google/uuid"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// MurabahaCode is the Murabaha financing product code.
const MurabahaCode = "murabaha"

// Ledger transaction codes Murabaha posts, added by ledger migration
// 00002_product_codes.sql.
const (
	txnMurabahaPurchase      = "murabaha_purchase"
	txnMurabahaSale          = "murabaha_sale"
	txnMurabahaInstalment    = "murabaha_instalment"
	txnMurabahaProfitRelease = "murabaha_profit_release"
	txnLatePaymentCharity    = "late_payment_charity"
	// Added by ledger migration 00004 (docs/design/product-engine.md).
	txnMurabahaEarlySettlement = "murabaha_early_settlement"
)

// Murabaha is Murabaha financing: the bank buys an asset from a supplier,
// owns it, and sells it to the customer at cost plus a profit fixed at
// signing, paid in monthly instalments. The profit is deferred at sale and
// released on each due date by the effective-rate schedule of
// internal/money. An instalment paid more than GraceDays late carries the
// contract's late charge, which is credited to the charity payable and
// never to bank income.
type Murabaha struct {
	GraceDays int
	// NonPerformingDays: once the oldest unpaid instalment is more than
	// this many days overdue, profit falling due is suspended until the
	// arrears are paid. Zero never suspends.
	NonPerformingDays int
}

// MurabahaV1 is the product as offered: 7 days' grace before a late
// charge, non-performing after 90 days overdue.
func MurabahaV1() *Murabaha { return &Murabaha{GraceDays: 7, NonPerformingDays: 90} }

// Code implements Product.
func (m *Murabaha) Code() string { return MurabahaCode }

// Validate implements Product.
func (m *Murabaha) Validate(c Contract) error {
	t := c.Murabaha
	if t == nil {
		return fmt.Errorf("%w: Murabaha terms are required", ErrInvalidContract)
	}
	if t.CustomerAccountID == uuid.Nil || t.LateChargeMinor < 0 {
		return fmt.Errorf("%w: customer_account_id is required and late_charge_minor may not be negative", ErrInvalidContract)
	}
	if _, err := m.Schedule(c); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidContract, err)
	}
	if t.SettleOn != "" {
		if _, err := ParseDate(t.SettleOn); err != nil {
			return fmt.Errorf("%w: settle_on: %w", ErrInvalidContract, err)
		}
	}
	if _, err := t.rebateShare(); err != nil {
		return fmt.Errorf("%w: settlement_rebate %q: %w", ErrInvalidContract, t.SettlementRebate, err)
	}
	if t.SettlementRebate != "" && t.SettleOn == "" {
		return fmt.Errorf("%w: settlement_rebate without settle_on", ErrInvalidContract)
	}
	return nil
}

// Schedule is the contract's instalment schedule, effective-rate method.
func (m *Murabaha) Schedule(c Contract) (money.Schedule, error) {
	t := c.Murabaha
	first, err := ParseDate(t.FirstDue)
	if err != nil {
		return money.Schedule{}, err
	}
	return money.EffectiveRateSchedule(money.Amount{Minor: t.CostMinor, Currency: c.Currency},
		money.Amount{Minor: t.ProfitMinor, Currency: c.Currency}, t.Instalments, first)
}

// MurabahaAccountCodes are the ledger codes of a contract's accounts: the
// asset while the bank owns it, the customer's receivable (cost plus
// profit) and the deferred profit (a contra account to the receivable).
func MurabahaAccountCodes(c Contract) (asset, receivable, deferred string) {
	p := "cust:" + c.CustomerID.String() + ":murabaha:" + c.ID.String()
	return p + ":asset", p + ":receivable", p + ":deferred_profit"
}

type murabahaAccounts struct {
	asset, receivable, deferred uuid.UUID
}

// accounts opens (or finds) the contract's accounts. Each has a balance
// limit that keeps it on its natural side, so the ledger refuses releasing
// more profit than was deferred or collecting more than is owed.
func (m *Murabaha) accounts(ctx context.Context, r *Run, c Contract) (murabahaAccounts, error) {
	ac, rc, dc := MurabahaAccountCodes(c)
	var a murabahaAccounts
	var err error
	open := func(code string, t ledgerv1.AccountType, limit ledgerv1.BalanceLimit) uuid.UUID {
		if err != nil {
			return uuid.Nil
		}
		var id uuid.UUID
		id, err = r.Ledger.OpenAccount(ctx, &ledgerv1.OpenAccountRequest{
			Code: code, Type: t, AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER,
			Currency: string(c.Currency), CustomerId: c.CustomerID.String(), ProductCode: MurabahaCode,
			BalanceLimit: limit,
		})
		return id
	}
	asset, liab := ledgerv1.AccountType_ACCOUNT_TYPE_ASSET, ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY
	cwd, dwc := ledgerv1.BalanceLimit_BALANCE_LIMIT_CREDITS_WITHIN_DEBITS, ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS
	a.asset = open(ac, asset, cwd)
	a.receivable = open(rc, asset, cwd)
	a.deferred = open(dc, liab, dwc)
	return a, err
}

// SetUp implements Product: the purchase (the bank pays the supplier and
// owns the asset), then the sale to the customer at cost plus profit. Two
// postings, so the bank's ownership is on the record between them.
func (m *Murabaha) SetUp(ctx context.Context, r *Run, c Contract) error {
	a, err := m.accounts(ctx, r, c)
	if err != nil {
		return err
	}
	bank, err := r.Bank(ctx, c.Currency)
	if err != nil {
		return err
	}
	t, cur := c.Murabaha, c.Currency
	if _, err := r.Post(ctx, &ledgerv1.PostRequest{
		IdempotencyKey: key(MurabahaCode, c.ID, "purchase"),
		Code:           txnMurabahaPurchase,
		Entries:        []*ledgerv1.Entry{leg(a.asset, debit, t.CostMinor, cur), leg(bank.Supplier, credit, t.CostMinor, cur)},
		Description:    "Murabaha asset purchase",
		ExternalRef:    c.ID.String(),
	}); err != nil {
		return err
	}
	sale := []*ledgerv1.Entry{
		leg(a.receivable, debit, t.CostMinor+t.ProfitMinor, cur),
		leg(a.asset, credit, t.CostMinor, cur),
	}
	if t.ProfitMinor > 0 {
		sale = append(sale, leg(a.deferred, credit, t.ProfitMinor, cur))
	}
	_, err = r.Post(ctx, &ledgerv1.PostRequest{
		IdempotencyKey: key(MurabahaCode, c.ID, "sale"),
		Code:           txnMurabahaSale,
		Entries:        sale,
		Description:    "Murabaha sale at cost plus profit",
		ExternalRef:    c.ID.String(),
	})
	return err
}

// EndOfDay implements Product. For every instalment due on or before the
// run date, in order, it collects the instalment from the customer's
// current account (stopping at the first one the account cannot pay, and
// trying again on the next run) and, once an instalment paid more than
// GraceDays late is collected, its late charge into the charity payable.
// It then releases the deferred profit of every instalment due, except
// while the contract is non-performing: from NonPerformingDays after the
// oldest unpaid due date, the profit of instalments falling due is
// suspended (left in deferred profit, reported as a memo) and released when
// the arrears are paid. On or after the settlement date, with nothing
// overdue, it settles the contract early: the customer pays the
// outstanding receivable less the rebate, and the deferred profit left
// after the rebate is released. Every effect has its own key, so earlier
// effects replay. Finally the accounts are checked against the schedule.
func (m *Murabaha) EndOfDay(ctx context.Context, r *Run, c Contract) error {
	a, err := m.accounts(ctx, r, c)
	if err != nil {
		return err
	}
	bank, err := r.Bank(ctx, c.Currency)
	if err != nil {
		return err
	}
	sched, err := m.Schedule(c)
	if err != nil {
		return err
	}
	t, cur := c.Murabaha, c.Currency
	n := len(sched.Instalments)

	// The horizon is the run date, or, for a contract already settled
	// early, the settlement date (the date the receivable reached zero), so
	// every later run recomputes the same settlement and replays it.
	horizon := r.Date
	settleOn, settling := t.settleOn()
	settling = settling && !r.Date.Before(settleOn)
	if settling {
		bal, err := r.balance(ctx, a.receivable)
		if err != nil {
			return err
		}
		if bal == 0 {
			es, err := r.Ledger.ListAllEntries(ctx, a.receivable)
			if err != nil {
				return err
			}
			if len(es) > 0 {
				horizon = es[len(es)-1].EffectiveDate
			}
		}
	}

	// 1. Collect, in order.
	var collected int64
	var unpaid *money.Instalment
	for i := range sched.Instalments {
		in := &sched.Instalments[i]
		if in.Due.After(horizon) {
			break
		}
		k := strconv.Itoa(in.Number)
		tx, err := r.Post(ctx, &ledgerv1.PostRequest{
			IdempotencyKey: key(MurabahaCode, c.ID, "instalment", k),
			Code:           txnMurabahaInstalment,
			Entries: []*ledgerv1.Entry{
				leg(t.CustomerAccountID, debit, in.Total.Minor, cur),
				leg(a.receivable, credit, in.Total.Minor, cur),
			},
			Description: fmt.Sprintf("Murabaha instalment %d of %d", in.Number, n),
			ExternalRef: c.ID.String(),
		})
		if err != nil {
			if !unpayable(err) {
				return err
			}
			r.Log.Info("murabaha instalment unpaid", "contract", c.ID, "instalment", in.Number,
				"due", in.Due.Format(time.DateOnly), "date", r.Date.Format(time.DateOnly))
			unpaid = in
			break
		}
		collected += in.Total.Minor
		lateAfter := in.Due.AddDate(0, 0, m.GraceDays)
		if t.LateChargeMinor == 0 || !ledgerclient.EffectiveDate(tx).After(lateAfter) {
			continue
		}
		if _, err := r.Post(ctx, &ledgerv1.PostRequest{
			IdempotencyKey: key(MurabahaCode, c.ID, "late_charge", k),
			Code:           txnLatePaymentCharity,
			Entries: []*ledgerv1.Entry{
				leg(t.CustomerAccountID, debit, t.LateChargeMinor, cur),
				leg(bank.Charity, credit, t.LateChargeMinor, cur),
			},
			Description: fmt.Sprintf("Late payment charge, instalment %d, paid to charity", in.Number),
			ExternalRef: c.ID.String(),
		}); err != nil {
			if !unpayable(err) {
				return err
			}
			// Collected on a later run; the instalment itself is settled.
			r.Log.Info("murabaha late charge unpaid", "contract", c.ID, "instalment", in.Number)
		}
	}

	// 2. Release the profit of instalments due, unless suspended.
	performing, npfFrom := m.Performing(unpaid, horizon)
	var released, suspended int64
	for _, in := range sched.Instalments {
		if in.Due.After(horizon) {
			break
		}
		if !performing && !in.Due.Before(npfFrom) {
			suspended += in.Profit.Minor
			continue
		}
		if in.Profit.Minor > 0 {
			if _, err := r.Post(ctx, &ledgerv1.PostRequest{
				IdempotencyKey: key(MurabahaCode, c.ID, "release", strconv.Itoa(in.Number)),
				Code:           txnMurabahaProfitRelease,
				Entries: []*ledgerv1.Entry{
					leg(a.deferred, debit, in.Profit.Minor, cur),
					leg(bank.MurabahaProfitIncome, credit, in.Profit.Minor, cur),
				},
				Description: fmt.Sprintf("Murabaha profit, instalment %d of %d", in.Number, n),
				ExternalRef: c.ID.String(),
			}); err != nil {
				return err
			}
		}
		released += in.Profit.Minor
	}
	if suspended > 0 {
		r.Log.Info("murabaha non-performing: profit suspended", "contract", c.ID,
			"suspended_minor", suspended, "oldest_unpaid", unpaid.Number,
			"non_performing_since", npfFrom.Format(time.DateOnly))
	}

	// 3. Early settlement.
	var settled, rebate int64
	if settling && unpaid == nil {
		share, err := t.rebateShare()
		if err != nil {
			return err
		}
		_, rb, err := m.Rebate(sched, horizon, share)
		if err != nil {
			return err
		}
		pay := t.CostMinor + t.ProfitMinor - collected - rb
		ok := true
		if pay+rb > 0 {
			if _, err := r.Post(ctx, &ledgerv1.PostRequest{
				IdempotencyKey: key(MurabahaCode, c.ID, "settlement", horizon.Format(time.DateOnly)),
				Code:           txnMurabahaEarlySettlement,
				Entries: nonZero(
					leg(t.CustomerAccountID, debit, pay, cur),
					leg(a.deferred, debit, rb, cur),
					leg(a.receivable, credit, pay+rb, cur)),
				Description: fmt.Sprintf("Murabaha early settlement, rebate (ibra') %d", rb),
				ExternalRef: c.ID.String(),
			}); err != nil {
				if !unpayable(err) {
					return err
				}
				r.Log.Info("murabaha early settlement unpaid", "contract", c.ID, "amount", pay)
				ok = false
			}
		}
		if ok {
			settled, rebate = pay+rb, rb
			if rest := t.ProfitMinor - released - rb; rest > 0 {
				if _, err := r.Post(ctx, &ledgerv1.PostRequest{
					IdempotencyKey: key(MurabahaCode, c.ID, "release", "settlement"),
					Code:           txnMurabahaProfitRelease,
					Entries: []*ledgerv1.Entry{
						leg(a.deferred, debit, rest, cur),
						leg(bank.MurabahaProfitIncome, credit, rest, cur),
					},
					Description: "Murabaha profit, early settlement",
					ExternalRef: c.ID.String(),
				}); err != nil {
					return err
				}
				released += rest
			}
		}
	}
	return m.reconcile(ctx, r, c, a, released+rebate, collected+settled)
}

// Performing reports whether a contract whose oldest unpaid instalment is
// unpaid (nil when nothing is overdue) is performing on date, and the first
// non-performing day: the day after NonPerformingDays past its due date.
// Zero NonPerformingDays never suspends.
func (m *Murabaha) Performing(unpaid *money.Instalment, date time.Time) (bool, time.Time) {
	if unpaid == nil || m.NonPerformingDays <= 0 {
		return true, time.Time{}
	}
	from := unpaid.Due.AddDate(0, 0, m.NonPerformingDays+1)
	return date.Before(from), from
}

// Rebate is the early settlement rebate (ibra') on date: the unearned
// profit is the profit of every instalment falling due after date (the
// instalment period the settlement falls in counts as earned), and the
// rebate is round_half_even(unearned x share).
func (m *Murabaha) Rebate(sched money.Schedule, date time.Time, share money.Rate) (unearned, rebate int64, err error) {
	for _, in := range sched.Instalments {
		if in.Due.After(date) {
			unearned += in.Profit.Minor
		}
	}
	rebate, err = money.Round(new(big.Rat).Mul(big.NewRat(unearned, 1), share.Rat()), money.HalfEven)
	return unearned, rebate, err
}

func (t *MurabahaTerms) settleOn() (time.Time, bool) {
	if t.SettleOn == "" {
		return time.Time{}, false
	}
	d, err := ParseDate(t.SettleOn)
	return d, err == nil
}

func (t *MurabahaTerms) rebateShare() (money.Rate, error) {
	if t.SettlementRebate == "" {
		return money.NewRate(0, 1)
	}
	return money.ParseRate(t.SettlementRebate)
}

func nonZero(legs ...*ledgerv1.Entry) []*ledgerv1.Entry {
	var out []*ledgerv1.Entry
	for _, l := range legs {
		if l.GetAmountMinor() != 0 {
			out = append(out, l)
		}
	}
	return out
}

func (m *Murabaha) reconcile(ctx context.Context, r *Run, c Contract, a murabahaAccounts, released, collected int64) error {
	t := c.Murabaha
	want := map[uuid.UUID]int64{
		a.asset:      0,
		a.receivable: t.CostMinor + t.ProfitMinor - collected,
		a.deferred:   t.ProfitMinor - released,
	}
	for id, w := range want {
		got, err := r.balance(ctx, id)
		if err != nil {
			return err
		}
		if got != w {
			return fmt.Errorf("%w: Murabaha %s account %s is %d, expected %d", ErrReconcile, c.ID, id, got, w)
		}
	}
	return nil
}

// unpayable: the customer's account cannot pay now (no funds, or not
// active). The effect is tried again on the next run.
func unpayable(err error) bool {
	return ledgerclient.IsReason(err, ledgerv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS) ||
		ledgerclient.IsReason(err, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE)
}
