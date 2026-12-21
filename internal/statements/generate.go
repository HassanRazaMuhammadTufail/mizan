package statements

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // Asia/Dubai must resolve on a minimal image

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
)

// Actor is sent as x-mizan-actor on every call.
const Actor = "system:statements"

// Ledger is the part of the ledger's gRPC client a statement reads. The
// generated LedgerServiceClient satisfies it.
type Ledger interface {
	GetAccount(ctx context.Context, in *ledgerv1.GetAccountRequest, opts ...grpc.CallOption) (*ledgerv1.Account, error)
	ListEntries(ctx context.Context, in *ledgerv1.ListEntriesRequest, opts ...grpc.CallOption) (*ledgerv1.ListEntriesResponse, error)
}

// Request asks for one account's statement for one month.
type Request struct {
	AccountID string
	// Month is "YYYY-MM".
	Month string
	// IBAN is the account's IBAN. It is validated and only its masked form
	// is kept. Optional.
	IBAN string
	// Holder is a display name to print. Optional; the ledger holds none, so
	// nothing is looked up.
	Holder string
}

// Generator reads the ledger and builds statements.
type Generator struct {
	Ledger Ledger
	// Now is the clock, for the "month is over" check. Default time.Now.
	Now func() time.Time
	// PageSize of ListEntries; default 500 (the ledger's maximum).
	PageSize int32
	// Attempts at reading a consistent view when the ledger moves under the
	// read; default 3.
	Attempts int
}

var monthPattern = regexp.MustCompile(`^(\d{4})-(0[1-9]|1[0-2])$`)

// Generate builds and checks the statement. It is read-only.
//
// It refuses (with an error, never a best-effort statement) when:
//   - the month is not over in Asia/Dubai;
//   - the account is not a customer account, or has entries in another
//     currency, or entries are not in business-date order;
//   - the sum of every entry the ledger lists differs from the ledger's
//     reported posted balance, or the closing balance (the ledger's balance
//     less every entry after the month) differs from opening + movements.
//
// Run it after the month's last business day has been closed.
func (g *Generator) Generate(ctx context.Context, r Request) (*Statement, error) {
	loc, err := time.LoadLocation(Timezone)
	if err != nil {
		return nil, fmt.Errorf("statements: %w", err)
	}
	m := monthPattern.FindStringSubmatch(r.Month)
	if m == nil {
		return nil, fmt.Errorf("%w: month %q, want YYYY-MM", ErrBadRequest, r.Month)
	}
	if _, err := uuid.Parse(r.AccountID); err != nil {
		return nil, fmt.Errorf("%w: account id: %w", ErrBadRequest, err)
	}
	masked := ""
	if strings.TrimSpace(r.IBAN) != "" {
		ib, err := iban.Parse(r.IBAN)
		if err != nil {
			return nil, fmt.Errorf("%w: iban: %w", ErrBadRequest, err)
		}
		masked = ib.Masked()
	}
	first, _ := time.Parse("2006-01", r.Month)
	next := first.AddDate(0, 1, 0)
	from, to := first.Format(time.DateOnly), next.AddDate(0, 0, -1).Format(time.DateOnly)

	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	if today := now().In(loc).Format(time.DateOnly); today < next.Format(time.DateOnly) {
		return nil, fmt.Errorf("%w: %s ends on %s and it is %s in %s", ErrMonthNotOver, r.Month, to, today, Timezone)
	}

	attempts := g.Attempts
	if attempts <= 0 {
		attempts = 3
	}
	var st *Statement
	for i := 0; i < attempts; i++ {
		st, err = g.once(ctx, loc, r, masked, from, to)
		if err != ErrLedgerMoved { //nolint:errorlint // sentinel returned unwrapped
			break
		}
	}
	if err != nil {
		return nil, err
	}
	st.Period = Period{Month: r.Month, From: from, To: to, Timezone: Timezone, Basis: "business_date"}
	if err := st.Seal(); err != nil {
		return nil, err
	}
	if err := Verify(st); err != nil {
		return nil, err
	}
	return st, nil
}

func (g *Generator) once(ctx context.Context, loc *time.Location, r Request, masked, from, to string) (*Statement, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, "x-mizan-actor", Actor)
	before, err := g.Ledger.GetAccount(ctx, &ledgerv1.GetAccountRequest{AccountId: r.AccountID})
	if err != nil {
		return nil, fmt.Errorf("statements: get account: %w", err)
	}
	if before.GetAccountClass() != ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER {
		return nil, fmt.Errorf("%w: account %s is not a customer account", ErrBadRequest, r.AccountID)
	}
	exp, err := money.Exponent(money.Currency(before.GetCurrency()))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadLedgerData, err)
	}
	creditNormal := true
	switch before.GetType() {
	case ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, ledgerv1.AccountType_ACCOUNT_TYPE_EQUITY, ledgerv1.AccountType_ACCOUNT_TYPE_REVENUE:
	case ledgerv1.AccountType_ACCOUNT_TYPE_ASSET, ledgerv1.AccountType_ACCOUNT_TYPE_EXPENSE:
		creditNormal = false
	default:
		return nil, fmt.Errorf("%w: account type %v", ErrBadLedgerData, before.GetType())
	}

	items, err := g.all(ctx, r.AccountID)
	if err != nil {
		return nil, err
	}
	after, err := g.Ledger.GetAccount(ctx, &ledgerv1.GetAccountRequest{AccountId: r.AccountID})
	if err != nil {
		return nil, fmt.Errorf("statements: get account: %w", err)
	}
	if after.GetPostedBalanceMinor() != before.GetPostedBalanceMinor() {
		return nil, ErrLedgerMoved
	}

	st := &Statement{
		SchemaVersion: SchemaVersion,
		Account: Account{ID: before.GetId(), Currency: before.GetCurrency(), Exponent: exp,
			NormalSide: map[bool]string{true: "credit", false: "debit"}[creditNormal],
			IBANMasked: masked, Holder: strings.TrimSpace(r.Holder)},
		Entries: []Line{},
		Holds:   []Hold{},
	}
	// items are newest first; the statement reads oldest first.
	var opening, net, later, prevDate = int64(0), int64(0), int64(0), ""
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		e := it.GetEntry()
		day := civil(it.GetEffectiveDate())
		if day == "" || day < prevDate {
			return nil, fmt.Errorf("%w: entry %d of the account is dated %q after %q", ErrBadLedgerData, len(items)-i, day, prevDate)
		}
		prevDate = day
		if e.GetCurrency() != before.GetCurrency() || e.GetAmountMinor() <= 0 {
			return nil, fmt.Errorf("%w: entry in %s for %d on %s", ErrBadLedgerData, e.GetCurrency(), e.GetAmountMinor(), day)
		}
		var debitSide bool
		switch e.GetSide() {
		case ledgerv1.EntrySide_ENTRY_SIDE_DEBIT:
			debitSide = true
		case ledgerv1.EntrySide_ENTRY_SIDE_CREDIT:
		default:
			return nil, fmt.Errorf("%w: entry side %v", ErrBadLedgerData, e.GetSide())
		}
		inPeriod := day >= from && day <= to
		posted := it.GetPostedAt().AsTime().In(loc).Format("2006-01-02T15:04:05-07:00")

		switch it.GetKind() {
		case ledgerv1.TransactionKind_TRANSACTION_KIND_PENDING:
			if inPeriod {
				side := "credit"
				if debitSide {
					side = "debit"
				}
				st.Holds = append(st.Holds, Hold{BusinessDate: day, PostedAt: posted, TransactionID: it.GetTransactionId(),
					Code: it.GetCode(), Description: it.GetDescription(), ExternalRef: it.GetExternalRef(),
					Side: side, AmountMinor: e.GetAmountMinor()})
			}
			continue
		case ledgerv1.TransactionKind_TRANSACTION_KIND_POSTED, ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING:
		default:
			return nil, fmt.Errorf("%w: entry of kind %v", ErrBadLedgerData, it.GetKind())
		}

		delta := e.GetAmountMinor()
		if debitSide == creditNormal {
			delta = -delta
		}
		switch {
		case day < from:
			opening, err = addMinor(opening, delta)
		case day > to:
			later, err = addMinor(later, delta)
		default:
			net, err = addMinor(net, delta)
			if err == nil {
				l := Line{Seq: len(st.Entries) + 1, BusinessDate: day, PostedAt: posted, TransactionID: it.GetTransactionId(),
					Kind: kindName(it.GetKind()), Code: it.GetCode(), Description: it.GetDescription(), ExternalRef: it.GetExternalRef(),
					RunningBalanceMinor: opening + net}
				if debitSide {
					l.DebitMinor = e.GetAmountMinor()
					st.Totals.DebitsMinor += l.DebitMinor
					st.Totals.DebitCount++
				} else {
					l.CreditMinor = e.GetAmountMinor()
					st.Totals.CreditsMinor += l.CreditMinor
					st.Totals.CreditCount++
				}
				st.Entries = append(st.Entries, l)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrBadLedgerData, err)
		}
	}
	st.Totals.HoldCount = len(st.Holds)
	st.OpeningBalanceMinor = opening
	st.ClosingBalanceMinor = opening + net

	// The tie to the ledger. Every entry listed must add up to the posted
	// balance the ledger reports, and the balance at the end of the month is
	// that balance less whatever came after.
	if got := opening + net + later; got != before.GetPostedBalanceMinor() {
		return nil, fmt.Errorf("%w: entries sum to %d, the ledger's posted balance is %d", ErrBalanceMismatch, got, before.GetPostedBalanceMinor())
	}
	if want := before.GetPostedBalanceMinor() - later; want != st.ClosingBalanceMinor {
		return nil, fmt.Errorf("%w: closing %d, the ledger's balance at month end is %d", ErrBalanceMismatch, st.ClosingBalanceMinor, want)
	}
	return st, nil
}

// all pages through the account's entries, newest first.
func (g *Generator) all(ctx context.Context, accountID string) ([]*ledgerv1.ListEntriesResponse_Item, error) {
	size := g.PageSize
	if size <= 0 {
		size = 500
	}
	var out []*ledgerv1.ListEntriesResponse_Item
	tok := ""
	for {
		resp, err := g.Ledger.ListEntries(ctx, &ledgerv1.ListEntriesRequest{AccountId: accountID, PageSize: size, PageToken: tok})
		if err != nil {
			return nil, fmt.Errorf("statements: list entries: %w", err)
		}
		out = append(out, resp.GetItems()...)
		if tok = resp.GetNextPageToken(); tok == "" {
			return out, nil
		}
	}
}

func civil(d *date.Date) string {
	if d == nil || d.GetYear() == 0 {
		return ""
	}
	return fmt.Sprintf("%04d-%02d-%02d", d.GetYear(), d.GetMonth(), d.GetDay())
}

func kindName(k ledgerv1.TransactionKind) string {
	if k == ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING {
		return "post_pending"
	}
	return "posted"
}
