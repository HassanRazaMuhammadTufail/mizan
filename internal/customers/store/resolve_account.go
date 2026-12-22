package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// ActionAccountResolved is one ResolveAccount call: subject the customer the
// IBAN belongs to, details the purpose, the ledger account and the outcome.
// Never the IBAN, not even masked.
const ActionAccountResolved = "pii.account_resolved"

// PurposeAccountResolution is the purpose recorded with every resolution.
const PurposeAccountResolution = "account_resolution"

// UnresolvedSubject is the audit subject when no account has the IBAN: there
// is no customer to name, and the IBAN must not be written.
const UnresolvedSubject = "unresolved"

// Outcomes of a resolution, as recorded in the audit row and counted.
const (
	AccountResolved = "resolved"
	AccountUnknown  = "account_not_found"
)

// ResolvedAccount is the account with an IBAN and its customer's status;
// everything else is zero unless Found.
type ResolvedAccount struct {
	Found          bool
	CustomerID     uuid.UUID
	CustomerStatus string
	Account        Account // OpenedAt is not read
}

// ResolveAccount finds the customer account with iban (electronic form) and
// records the read, in one transaction. No such account is an answer, not an
// error, so its audit row commits too. Errors are a read or the audit write
// that failed; nothing is recorded then.
func (s *Store) ResolveAccount(ctx context.Context, id db.Identity, iban string) (ResolvedAccount, error) {
	var out ResolvedAccount
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.GetAccountByIBAN(ctx, iban)
		if errors.Is(err, pgx.ErrNoRows) {
			return s.audit.Record(ctx, tx, ActionAccountResolved, UnresolvedSubject, map[string]any{
				"purpose": PurposeAccountResolution, "outcome": AccountUnknown})
		}
		if err != nil {
			return err
		}
		out = ResolvedAccount{Found: true, CustomerID: r.CustomerID, CustomerStatus: string(r.Status),
			Account: Account{LedgerAccountID: r.LedgerAccountID, IBAN: r.Iban, Currency: r.Currency, ProductCode: r.ProductCode}}
		return s.audit.Record(ctx, tx, ActionAccountResolved, r.CustomerID.String(), map[string]any{
			"purpose": PurposeAccountResolution, "outcome": AccountResolved, "ledger_account_id": r.LedgerAccountID.String()})
	})
	if err != nil {
		return ResolvedAccount{}, err
	}
	return out, nil
}
