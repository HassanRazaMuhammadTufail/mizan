package product

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// MurabahaCode is the Murabaha financing product code.
const MurabahaCode = "murabaha"

// Ledger transaction codes Murabaha posts. They are not in ledger migration
// 00001; docs/design/product-engine.md gives the additive migration
// (internal/product/testdata/ledger_00002_product_codes.sql is the same SQL,
// applied by the tests).
const (
	txnMurabahaPurchase      = "murabaha_purchase"
	txnMurabahaSale          = "murabaha_sale"
	txnMurabahaInstalment    = "murabaha_instalment"
	txnMurabahaProfitRelease = "murabaha_profit_release"
	txnLatePaymentCharity    = "late_payment_charity"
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
}

// MurabahaV1 is the product as offered: 7 days' grace before a late charge.
func MurabahaV1() *Murabaha { return &Murabaha{GraceDays: 7} }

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
// run date, in order: release its deferred profit; collect it from the
// customer's current account (stopping at the first one the account cannot
// pay, and trying again on the next run); and, once an instalment paid more
// than GraceDays late is collected, collect its late charge into the
// charity payable. Every effect has its own key, so earlier effects replay.
// Finally the receivable and deferred profit are checked against the
// schedule.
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
	var released, collected int64
	paying := true
	for _, in := range sched.Instalments {
		if in.Due.After(r.Date) {
			break
		}
		n := strconv.Itoa(in.Number)
		if in.Profit.Minor > 0 {
			if _, err := r.Post(ctx, &ledgerv1.PostRequest{
				IdempotencyKey: key(MurabahaCode, c.ID, "release", n),
				Code:           txnMurabahaProfitRelease,
				Entries: []*ledgerv1.Entry{
					leg(a.deferred, debit, in.Profit.Minor, cur),
					leg(bank.MurabahaProfitIncome, credit, in.Profit.Minor, cur),
				},
				Description: fmt.Sprintf("Murabaha profit, instalment %d of %d", in.Number, len(sched.Instalments)),
				ExternalRef: c.ID.String(),
			}); err != nil {
				return err
			}
		}
		released += in.Profit.Minor
		if !paying {
			continue
		}
		tx, err := r.Post(ctx, &ledgerv1.PostRequest{
			IdempotencyKey: key(MurabahaCode, c.ID, "instalment", n),
			Code:           txnMurabahaInstalment,
			Entries: []*ledgerv1.Entry{
				leg(t.CustomerAccountID, debit, in.Total.Minor, cur),
				leg(a.receivable, credit, in.Total.Minor, cur),
			},
			Description: fmt.Sprintf("Murabaha instalment %d of %d", in.Number, len(sched.Instalments)),
			ExternalRef: c.ID.String(),
		})
		if err != nil {
			if !unpayable(err) {
				return err
			}
			r.Log.Info("murabaha instalment unpaid", "contract", c.ID, "instalment", in.Number,
				"due", in.Due.Format(time.DateOnly), "date", r.Date.Format(time.DateOnly))
			paying = false
			continue
		}
		collected += in.Total.Minor
		lateAfter := in.Due.AddDate(0, 0, m.GraceDays)
		if t.LateChargeMinor == 0 || !ledgerclient.EffectiveDate(tx).After(lateAfter) {
			continue
		}
		if _, err := r.Post(ctx, &ledgerv1.PostRequest{
			IdempotencyKey: key(MurabahaCode, c.ID, "late_charge", n),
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
	return m.reconcile(ctx, r, c, a, released, collected)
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
