package recon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
)

// StatementSource gives the rail's camt.053 statements of Mizan's accounts
// for a business date.
type StatementSource interface {
	Statements(ctx context.Context, date time.Time) ([]iso20022.Statement, error)
}

// LedgerSource reads the ledger.
type LedgerSource interface {
	// DayClosed reports whether the ledger has closed date. A date the
	// ledger never opened is an error.
	DayClosed(ctx context.Context, date time.Time) (bool, error)
	// SettlementPostings is every money-moving transaction dated date on the
	// settlement account, netted per transaction.
	SettlementPostings(ctx context.Context, date time.Time) ([]LedgerPosting, error)
}

// PaymentSource reads payments records.
type PaymentSource interface {
	// Lookup returns the payments with these UETRs or ids, the payments
	// those return, and the returns of those payments.
	Lookup(ctx context.Context, uetrs, ids []string) ([]Payment, error)
}

// ---------------------------------------------------------------------------
// Rail
// ---------------------------------------------------------------------------

// RailStatements fetches camt.053 statements from the rail's participant API
// (GET /v1/camt053), over the given client (mutual TLS: the read-only
// statement certificate, or Mizan's participant certificate).
//
// With no Accounts it asks for the participant-wide statement: one camt.053
// of every booking on every account Mizan holds at the rail, so an inbound
// payment to an IBAN nobody listed is still on it. With Accounts it reads one
// statement per IBAN instead (the older mode, kept as a fallback), which
// misses inbound payments to an account not listed; see
// docs/design/reconciliation.md.
type RailStatements struct {
	BaseURL string
	Client  *http.Client
	// Accounts, if set, are electronic IBANs to read one by one; never
	// logged or reported.
	Accounts []string
	// Currency picks the currency of the participant-wide statement (which
	// has one). Empty lets the rail choose, which it does only when Mizan
	// has activity in a single currency.
	Currency string
}

// ErrStatement is a statement that cannot be used.
var ErrStatement = errors.New("recon: unusable camt.053")

// Statements implements StatementSource. A rail with no activity at all (or
// an account with none, ever: 404) has an empty statement.
func (r RailStatements) Statements(ctx context.Context, d time.Time) ([]iso20022.Statement, error) {
	day := d.Format(time.DateOnly)
	if len(r.Accounts) == 0 {
		q := url.Values{"date": {day}}
		if r.Currency != "" {
			q.Set("currency", r.Currency)
		}
		st, found, err := r.fetch(ctx, q, "participant", func(st iso20022.Statement) error { return checkParticipant(st, d) })
		if err != nil || !found {
			return nil, err
		}
		return []iso20022.Statement{st}, nil
	}
	var out []iso20022.Statement
	for _, acct := range r.Accounts {
		q := url.Values{"account": {acct}, "date": {day}}
		st, found, err := r.fetch(ctx, q, maskIBAN(acct), func(st iso20022.Statement) error { return checkStatement(st, acct, d) })
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, st)
		}
	}
	return out, nil
}

// fetch gets and checks one statement. what names it in errors (an IBAN is
// masked). found is false for a 404.
func (r RailStatements) fetch(ctx context.Context, q url.Values, what string, check func(iso20022.Statement) error) (st iso20022.Statement, found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(r.BaseURL, "/")+"/v1/camt053?"+q.Encode(), nil)
	if err != nil {
		return st, false, errors.New("recon: rail statement request could not be built")
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		// The URL may carry an IBAN: report the masked form only.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return st, false, fmt.Errorf("recon: rail statement of %s: %w", what, err)
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, iso20022.MaxMessageSize+1))
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return st, false, nil
	case resp.StatusCode != http.StatusOK:
		return st, false, fmt.Errorf("recon: rail statement of %s: HTTP %d", what, resp.StatusCode)
	case rerr != nil:
		return st, false, fmt.Errorf("recon: rail statement of %s: %w", what, rerr)
	}
	if st, err = iso20022.ParseStatement(body); err != nil {
		return st, false, fmt.Errorf("%w: account %s: %w", ErrStatement, what, err)
	}
	if err := check(st); err != nil {
		return st, false, fmt.Errorf("%w: account %s: %w", ErrStatement, what, err)
	}
	return st, true, nil
}

// checkStatement refuses a statement for another account or day, or whose
// entries do not take the opening balance to the closing one.
func checkStatement(st iso20022.Statement, acct string, d time.Time) error {
	if st.AccountIBAN != acct {
		return errors.New("statement is for another account")
	}
	return checkArithmetic(st, d)
}

// checkParticipant checks a participant-wide statement: it must be one (no
// IBAN), then add up like any other.
func checkParticipant(st iso20022.Statement, d time.Time) error {
	if st.AccountIBAN != "" || st.AccountOther == "" {
		return errors.New("statement is not the participant-wide one")
	}
	return checkArithmetic(st, d)
}

func checkArithmetic(st iso20022.Statement, d time.Time) error {
	var opening, closing *int64
	for _, b := range st.Balances {
		v := b.Amount.Minor
		if b.Indicator == iso20022.Debit {
			v = -v
		}
		switch b.Type {
		case iso20022.BalanceOpening:
			opening = &v
		case iso20022.BalanceClosing:
			closing = &v
		}
	}
	if opening == nil || closing == nil {
		return errors.New("statement lacks an opening or closing balance")
	}
	sum := *opening
	for _, e := range st.Entries {
		if !e.BookingDate.Equal(d) {
			return errors.New("entry booked on another day")
		}
		if e.UETR == "" {
			return errors.New("entry without a UETR")
		}
		if e.Amount.Currency != st.Currency {
			return errors.New("entry in another currency than the account")
		}
		sum += signed(e)
	}
	if sum != *closing {
		return errors.New("entries do not take the opening balance to the closing balance")
	}
	return nil
}

func signed(e iso20022.Entry) int64 {
	if e.Indicator == iso20022.Debit {
		return -e.Amount.Minor
	}
	return e.Amount.Minor
}

// RailEntries flattens statements into signed entries.
func RailEntries(sts []iso20022.Statement) []RailEntry {
	var out []RailEntry
	for _, st := range sts {
		for _, e := range st.Entries {
			out = append(out, RailEntry{UETR: strings.ToLower(e.UETR), Currency: e.Amount.Currency, Minor: signed(e)})
		}
	}
	return out
}

func maskIBAN(s string) string {
	if i, err := iban.Parse(s); err == nil {
		return i.Masked()
	}
	return "(invalid IBAN)"
}

// ---------------------------------------------------------------------------
// Ledger
// ---------------------------------------------------------------------------

// LedgerClient is the part of the ledger API reconciliation calls: the
// recon service needs GetBusinessDay, GetAccount and ListEntries.
type LedgerClient interface {
	GetBusinessDay(ctx context.Context, in *ledgerv1.GetBusinessDayRequest, opts ...grpc.CallOption) (*ledgerv1.BusinessDay, error)
	GetAccount(ctx context.Context, in *ledgerv1.GetAccountRequest, opts ...grpc.CallOption) (*ledgerv1.Account, error)
	ListEntries(ctx context.Context, in *ledgerv1.ListEntriesRequest, opts ...grpc.CallOption) (*ledgerv1.ListEntriesResponse, error)
}

// Actor is sent as x-mizan-actor on every ledger call and written in recon's
// audit log for what the reconciler does.
const Actor = "system:recon"

// GRPCLedger reads the ledger over its API.
type GRPCLedger struct {
	Client              LedgerClient
	SettlementAccountID string
}

func pbDate(d time.Time) *date.Date {
	return &date.Date{Year: int32(d.Year()), Month: int32(d.Month()), Day: int32(d.Day())} //nolint:gosec // calendar fields fit
}

func civilOf(d *date.Date) time.Time {
	return time.Date(int(d.GetYear()), time.Month(d.GetMonth()), int(d.GetDay()), 0, 0, 0, 0, time.UTC)
}

func ledgerCtx(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-mizan-actor", Actor)
}

// ErrDayNotFound is a date the ledger never opened.
var ErrDayNotFound = errors.New("recon: the ledger has no such business day")

// DayClosed implements LedgerSource.
func (g GRPCLedger) DayClosed(ctx context.Context, d time.Time) (bool, error) {
	bd, err := g.Client.GetBusinessDay(ledgerCtx(ctx), &ledgerv1.GetBusinessDayRequest{BusinessDate: pbDate(d)})
	if status.Code(err) == codes.NotFound {
		return false, ErrDayNotFound
	}
	if err != nil {
		return false, fmt.Errorf("recon: ledger GetBusinessDay: %w", err)
	}
	return bd.GetStatus() == ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_CLOSED, nil
}

// SettlementPostings implements LedgerSource. ListEntries is newest first;
// entry ids grow and a transaction is dated with the open day, which only
// moves forward, so once a page reaches a day before date nothing older can
// be dated date. Holds (pending) move no money and are left out; voids have
// no entries.
func (g GRPCLedger) SettlementPostings(ctx context.Context, d time.Time) ([]LedgerPosting, error) {
	ctx = ledgerCtx(ctx)
	acct, err := g.Client.GetAccount(ctx, &ledgerv1.GetAccountRequest{AccountId: g.SettlementAccountID})
	if err != nil {
		return nil, fmt.Errorf("recon: ledger GetAccount: %w", err)
	}
	if acct.GetAccountClass() != ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT || acct.GetType() != ledgerv1.AccountType_ACCOUNT_TYPE_ASSET {
		return nil, errors.New("recon: the configured settlement account is not an asset settlement account")
	}
	var order []string
	byTxn := map[string]*LedgerPosting{}
	token := ""
	for {
		page, err := g.Client.ListEntries(ctx, &ledgerv1.ListEntriesRequest{AccountId: g.SettlementAccountID, PageSize: 500, PageToken: token})
		if err != nil {
			return nil, fmt.Errorf("recon: ledger ListEntries: %w", err)
		}
		older := false
		for _, it := range page.GetItems() {
			day := civilOf(it.GetEffectiveDate())
			if day.Before(d) {
				older = true
				continue
			}
			if !day.Equal(d) || it.GetKind() == ledgerv1.TransactionKind_TRANSACTION_KIND_PENDING {
				continue
			}
			e := it.GetEntry()
			v := e.GetAmountMinor()
			if e.GetSide() == ledgerv1.EntrySide_ENTRY_SIDE_CREDIT {
				v = -v
			}
			p := byTxn[it.GetTransactionId()]
			if p == nil {
				p = &LedgerPosting{TxnID: it.GetTransactionId(), Code: it.GetCode(), ExternalRef: it.GetExternalRef(), Currency: e.GetCurrency()}
				byTxn[p.TxnID] = p
				order = append(order, p.TxnID)
			}
			p.Minor += v
		}
		token = page.GetNextPageToken()
		if older || token == "" {
			break
		}
	}
	out := make([]LedgerPosting, 0, len(order))
	for _, id := range order {
		out = append(out, *byTxn[id])
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Payments
// ---------------------------------------------------------------------------

// PGPayments reads the payments database over a pool logged in as a member
// of mizan_payments_reader, which sees masked columns only. It stands in for
// a payments read RPC (docs/design/reconciliation.md); it writes nothing.
type PGPayments struct {
	Pool *pgxpool.Pool
}

// Lookup implements PaymentSource.
func (p PGPayments) Lookup(ctx context.Context, uetrs, ids []string) ([]Payment, error) {
	var uu []uuid.UUID
	for _, s := range ids {
		if u, err := uuid.Parse(s); err == nil {
			uu = append(uu, u)
		}
	}
	if uetrs == nil {
		uetrs = []string{}
	}
	if uu == nil {
		uu = []uuid.UUID{}
	}
	rows, err := p.Pool.Query(ctx, `
		WITH base AS (
		  SELECT id, original_payment_id FROM payments.payments
		  WHERE uetr = ANY($1::text[]) OR id = ANY($2::uuid[])
		), linked AS (
		  SELECT id FROM base
		  UNION SELECT original_payment_id FROM base WHERE original_payment_id IS NOT NULL
		  UNION SELECT r.id FROM payments.payments r WHERE r.original_payment_id IN (SELECT id FROM base)
		)
		SELECT id::text, kind::text, state::text, coalesce(uetr, ''), currency, amount_minor,
		       coalesce(original_payment_id::text, '')
		FROM payments.payments WHERE id IN (SELECT id FROM linked) ORDER BY id`, uetrs, uu)
	if err != nil {
		return nil, fmt.Errorf("recon: read payments: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Payment, error) {
		var x Payment
		err := r.Scan(&x.ID, &x.Kind, &x.State, &x.UETR, &x.Currency, &x.Amount, &x.OriginalID)
		return x, err
	})
	if err != nil {
		return nil, fmt.Errorf("recon: read payments: %w", err)
	}
	return out, nil
}
