package product

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// ErrBusinessDate means the ledger booked a new posting into a business day
// other than the one the run is for. The run stops: every computation of
// the day assumed the days before it were closed.
var ErrBusinessDate = errors.New("product: ledger business day is not the run date")

// ErrReconcile means a product account's ledger balance differs from what
// the engine computed from the ledger's own history.
var ErrReconcile = errors.New("product: ledger balance does not reconcile")

// Config builds an Engine.
type Config struct {
	Ledger   *ledgerclient.Client
	Book     Book
	Products []Product
	// SupplierAccountCode is the settlement account the bank pays Murabaha
	// suppliers from. Default "settlement:aani:<currency>".
	SupplierAccountCode string
	Logger              *slog.Logger
}

// Engine runs the products of every contract in the book for a business
// date.
type Engine struct {
	ledger   *ledgerclient.Client
	book     Book
	products map[string]Product
	supplier string
	log      *slog.Logger
}

// NewEngine checks the configuration.
func NewEngine(cfg Config) (*Engine, error) {
	if cfg.Ledger == nil || cfg.Book == nil || len(cfg.Products) == 0 {
		return nil, errors.New("product: engine needs a ledger, a book and products")
	}
	e := &Engine{ledger: cfg.Ledger, book: cfg.Book, products: map[string]Product{},
		supplier: cfg.SupplierAccountCode, log: cfg.Logger}
	if e.log == nil {
		e.log = slog.Default()
	}
	for _, p := range cfg.Products {
		if _, dup := e.products[p.Code()]; dup {
			return nil, fmt.Errorf("product: %s registered twice", p.Code())
		}
		e.products[p.Code()] = p
	}
	return e, nil
}

// Report says what one run did.
type Report struct {
	Date      time.Time
	Contracts int
	// Posted counts transactions written by this run; Replayed counts
	// requests the ledger had already recorded (same idempotency key).
	Posted, Replayed int
	// Failed lists the contracts whose run returned an error.
	Failed []uuid.UUID
}

// RunDay sets up every contract (idempotent) and runs its product's daily
// hook for date, which must be the ledger's open business day. Contracts
// are independent: one failing does not stop the rest, except for
// ErrBusinessDate, which stops the run. The returned error joins every
// failure. Rerunning a date, after a crash or not, posts only what is
// missing.
func (e *Engine) RunDay(ctx context.Context, date time.Time) (Report, error) {
	r := &Run{Date: civil(date), Ledger: e.ledger, Log: e.log, engine: e, banks: map[money.Currency]Bank{}}
	rep := Report{Date: r.Date}
	cs, err := e.book.Contracts(ctx)
	if err != nil {
		return rep, err
	}
	var errs []error
	for _, c := range cs {
		rep.Contracts++
		if err := e.runContract(ctx, r, c); err != nil {
			rep.Failed = append(rep.Failed, c.ID)
			errs = append(errs, fmt.Errorf("contract %s (%s): %w", c.ID, c.Product, err))
			if errors.Is(err, ErrBusinessDate) || ctx.Err() != nil {
				break
			}
		}
	}
	rep.Posted, rep.Replayed = r.posted, r.replayed
	e.log.Info("product run", "date", r.Date.Format(time.DateOnly), "contracts", rep.Contracts,
		"posted", rep.Posted, "replayed", rep.Replayed, "failed", len(rep.Failed))
	return rep, errors.Join(errs...)
}

func (e *Engine) runContract(ctx context.Context, r *Run, c Contract) error {
	p, ok := e.products[c.Product]
	if !ok {
		return fmt.Errorf("%w: unknown product %q", ErrInvalidContract, c.Product)
	}
	if _, err := money.Exponent(c.Currency); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidContract, err)
	}
	if c.ID == uuid.Nil || c.CustomerID == uuid.Nil {
		return fmt.Errorf("%w: id and customer_id are required", ErrInvalidContract)
	}
	if err := p.Validate(c); err != nil {
		return err
	}
	if err := p.SetUp(ctx, r, c); err != nil {
		return fmt.Errorf("set-up: %w", err)
	}
	if err := p.EndOfDay(ctx, r, c); err != nil {
		return fmt.Errorf("end of day: %w", err)
	}
	return nil
}

// Bank is the bank's own accounts the products post to, in one currency.
type Bank struct {
	// WakalaProfitExpense: expected profit owed to Wakala depositors. Hot.
	WakalaProfitExpense uuid.UUID
	// MurabahaProfitIncome: Murabaha profit as it is released. Hot.
	MurabahaProfitIncome uuid.UUID
	// Charity: late payment charges, held for charity. Never income.
	Charity uuid.UUID
	// Supplier: the settlement account Murabaha purchases are paid from.
	Supplier uuid.UUID
}

// Bank account codes, one set per currency.
func bankCodes(cur money.Currency) (expense, income, charity string) {
	c := string(cur)
	return "expense:profit:wakala:" + c, "income:profit:murabaha:" + c, "suspense:charity:" + c
}

// Run is one engine run for one business date. Products post through it.
type Run struct {
	Date   time.Time
	Ledger *ledgerclient.Client
	Log    *slog.Logger

	engine           *Engine
	banks            map[money.Currency]Bank
	posted, replayed int
}

// Bank opens (or finds) the bank's product accounts in cur.
func (r *Run) Bank(ctx context.Context, cur money.Currency) (Bank, error) {
	if b, ok := r.banks[cur]; ok {
		return b, nil
	}
	expense, income, charity := bankCodes(cur)
	supplier := r.engine.supplier
	if supplier == "" {
		supplier = "settlement:aani:" + string(cur)
	}
	none := ledgerv1.BalanceLimit_BALANCE_LIMIT_NONE
	var b Bank
	var err error
	open := func(code string, t ledgerv1.AccountType, cl ledgerv1.AccountClass, hot bool) uuid.UUID {
		if err != nil {
			return uuid.Nil
		}
		var id uuid.UUID
		id, err = r.Ledger.OpenAccount(ctx, &ledgerv1.OpenAccountRequest{Code: code, Type: t, AccountClass: cl,
			Currency: string(cur), BalanceLimit: none, IsHot: hot})
		return id
	}
	b.WakalaProfitExpense = open(expense, ledgerv1.AccountType_ACCOUNT_TYPE_EXPENSE, ledgerv1.AccountClass_ACCOUNT_CLASS_EXPENSE, true)
	b.MurabahaProfitIncome = open(income, ledgerv1.AccountType_ACCOUNT_TYPE_REVENUE, ledgerv1.AccountClass_ACCOUNT_CLASS_INCOME, true)
	b.Charity = open(charity, ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, ledgerv1.AccountClass_ACCOUNT_CLASS_SUSPENSE, false)
	b.Supplier = open(supplier, ledgerv1.AccountType_ACCOUNT_TYPE_ASSET, ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, false)
	if err != nil {
		return Bank{}, err
	}
	r.banks[cur] = b
	return b, nil
}

// Post posts one effect of the run. A replay (the key was posted before)
// is counted and returned as is. A new posting must land in the run's
// business date, or the run stops with ErrBusinessDate.
func (r *Run) Post(ctx context.Context, req *ledgerv1.PostRequest) (*ledgerv1.Transaction, error) {
	t, err := r.Ledger.Post(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("post %s: %w", req.GetIdempotencyKey(), err)
	}
	if t.GetReplayed() {
		r.replayed++
		return t, nil
	}
	r.posted++
	if eff := ledgerclient.EffectiveDate(t); !eff.Equal(r.Date) {
		return t, fmt.Errorf("%w: %s posted into %s, run is for %s", ErrBusinessDate,
			req.GetIdempotencyKey(), eff.Format(time.DateOnly), r.Date.Format(time.DateOnly))
	}
	return t, nil
}

// balance returns an account's posted balance in its natural direction.
func (r *Run) balance(ctx context.Context, id uuid.UUID) (int64, error) {
	a, err := r.Ledger.Account(ctx, id)
	if err != nil {
		return 0, err
	}
	return a.GetPostedBalanceMinor(), nil
}

func leg(acct uuid.UUID, side ledgerv1.EntrySide, amt int64, cur money.Currency) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountId: acct.String(), Side: side, AmountMinor: amt, Currency: string(cur)}
}

const (
	debit  = ledgerv1.EntrySide_ENTRY_SIDE_DEBIT
	credit = ledgerv1.EntrySide_ENTRY_SIDE_CREDIT
)
