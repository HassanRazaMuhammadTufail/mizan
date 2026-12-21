package service

import (
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
)

// Limits from the contract and the schema.
const (
	maxKeyLen         = 200 // transactions.idempotency_key
	maxDescriptionLen = 140 // transactions.description
	maxExternalRefLen = 64  // transactions.external_ref
	maxEntries        = 100 // more legs than any product needs
	maxAccountCodeLen = 128
	maxProductCodeLen = 64
	defaultPageSize   = 50
	maxPageSize       = 500
)

var (
	currencyPattern    = regexp.MustCompile(`^[A-Z]{3}$`)
	txnCodePattern     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	accountCodePattern = regexp.MustCompile(`^[A-Za-z0-9:_.-]+$`)
)

func parseID(field, s string) (uuid.UUID, error) {
	if s == "" {
		return uuid.Nil, invalid(field, "is required")
	}
	id, err := uuid.Parse(s)
	if err != nil || len(s) != 36 {
		return uuid.Nil, invalid(field, "must be a UUID in canonical form")
	}
	return id, nil
}

// moneyFields are the fields every money-moving request carries.
type moneyFields struct {
	key, code, description, externalRef, counterpartyRef string
}

func (m moneyFields) validate() error {
	if m.key == "" || len(m.key) > maxKeyLen || !utf8.ValidString(m.key) {
		return invalid("idempotency_key", fmt.Sprintf("must be 1 to %d characters", maxKeyLen))
	}
	if !txnCodePattern.MatchString(m.code) {
		return invalid("code", "must be a transaction code such as transfer")
	}
	if !utf8.ValidString(m.description) || utf8.RuneCountInString(m.description) > maxDescriptionLen {
		return invalid("description", fmt.Sprintf("must be at most %d characters", maxDescriptionLen))
	}
	if !utf8.ValidString(m.externalRef) || utf8.RuneCountInString(m.externalRef) > maxExternalRefLen {
		return invalid("external_ref", fmt.Sprintf("must be at most %d characters", maxExternalRefLen))
	}
	// counterparty_ref's format (masked IBAN or id) is enforced by the
	// database and comes back as INVALID_COUNTERPARTY_REF.
	return nil
}

// header is the transaction row common to every kind, before the
// kind-specific columns are set.
func (m moneyFields) header(id uuid.UUID, kind sqlcgen.LedgerTxnKind, hash []byte) sqlcgen.InsertTransactionParams {
	return sqlcgen.InsertTransactionParams{
		ID:              id,
		Kind:            kind,
		Code:            m.code,
		IdempotencyKey:  m.key,
		RequestHash:     hash,
		Description:     text(m.description),
		ExternalRef:     text(m.externalRef),
		CounterpartyRef: text(m.counterpartyRef),
	}
}

// validateEntries checks each leg's shape. Whether the legs balance, and
// whether there are at least two, is the database's rule (UNBALANCED).
func validateEntries(entries []*ledgerv1.Entry) ([]store.Leg, error) {
	if len(entries) > maxEntries {
		return nil, invalid("entries", fmt.Sprintf("at most %d entries", maxEntries))
	}
	legs := make([]store.Leg, 0, len(entries))
	for i, e := range entries {
		f := func(name string) string { return fmt.Sprintf("entries[%d].%s", i, name) }
		id, err := parseID(f("account_id"), e.GetAccountId())
		if err != nil {
			return nil, err
		}
		side, ok := entrySides[e.GetSide()]
		if !ok {
			return nil, invalid(f("side"), "must be DEBIT or CREDIT")
		}
		if e.GetAmountMinor() <= 0 {
			return nil, invalid(f("amount_minor"), "must be greater than zero")
		}
		if !currencyPattern.MatchString(e.GetCurrency()) {
			return nil, invalid(f("currency"), "must be an ISO 4217 code such as AED")
		}
		legs = append(legs, store.Leg{AccountID: id, Side: side, Amount: e.GetAmountMinor(), Currency: e.GetCurrency()})
	}
	return legs, nil
}

func validateExpiry(ts *timestamppb.Timestamp) (pgtype.Timestamptz, error) {
	if ts == nil {
		return pgtype.Timestamptz{}, nil
	}
	if err := ts.CheckValid(); err != nil {
		return pgtype.Timestamptz{}, invalid("expires_at", "must be a valid timestamp")
	}
	// Postgres keeps microseconds; truncating here makes the first answer
	// and every replay identical.
	return pgtype.Timestamptz{Time: ts.AsTime().Truncate(time.Microsecond), Valid: true}, nil
}

func validateOpenAccount(r *ledgerv1.OpenAccountRequest) (store.OpenAccountParams, error) {
	var p store.OpenAccountParams
	if len(r.GetCode()) > maxAccountCodeLen || !accountCodePattern.MatchString(r.GetCode()) {
		return p, invalid("code", fmt.Sprintf("must be 1 to %d of A-Z a-z 0-9 : _ . -", maxAccountCodeLen))
	}
	typ, ok := accountTypes[r.GetType()]
	if !ok {
		return p, invalid("type", "is required")
	}
	class, ok := accountClasses[r.GetAccountClass()]
	if !ok {
		return p, invalid("account_class", "is required")
	}
	if !currencyPattern.MatchString(r.GetCurrency()) {
		return p, invalid("currency", "must be an ISO 4217 code such as AED")
	}
	var customer pgtype.UUID
	switch {
	case class == sqlcgen.LedgerAccountClassCustomer:
		id, err := parseID("customer_id", r.GetCustomerId())
		if err != nil {
			return p, err
		}
		customer = pgUUID(id)
	case r.GetCustomerId() != "":
		return p, invalid("customer_id", "is only for customer accounts")
	}
	if !utf8.ValidString(r.GetProductCode()) || len(r.GetProductCode()) > maxProductCodeLen {
		return p, invalid("product_code", fmt.Sprintf("must be at most %d characters", maxProductCodeLen))
	}
	limit := sqlcgen.LedgerBalanceLimitNone
	if r.GetBalanceLimit() != ledgerv1.BalanceLimit_BALANCE_LIMIT_UNSPECIFIED {
		if limit, ok = balanceLimits[r.GetBalanceLimit()]; !ok {
			return p, invalid("balance_limit", "is not a known limit")
		}
	}
	if r.GetOverdraftLimitMinor() < 0 {
		return p, invalid("overdraft_limit_minor", "must not be negative")
	}
	if r.GetIsHot() {
		if class == sqlcgen.LedgerAccountClassCustomer {
			return p, invalid("is_hot", "only internal accounts can be hot")
		}
		if limit != sqlcgen.LedgerBalanceLimitNone {
			return p, invalid("is_hot", "a hot account cannot have a balance limit")
		}
	}
	return store.OpenAccountParams{
		Code:           r.GetCode(),
		Type:           typ,
		AccountClass:   class,
		Currency:       r.GetCurrency(),
		CustomerID:     customer,
		ProductCode:    text(r.GetProductCode()),
		BalanceLimit:   limit,
		OverdraftLimit: r.GetOverdraftLimitMinor(),
		IsHot:          r.GetIsHot(),
	}, nil
}

func validateAccountChange(r *ledgerv1.RequestAccountChangeRequest) (store.ChangeParams, error) {
	var p store.ChangeParams
	id, err := parseID("account_id", r.GetAccountId())
	if err != nil {
		return p, err
	}
	p.AccountID = id
	statusSet := r.GetNewStatus() != ledgerv1.AccountStatus_ACCOUNT_STATUS_UNSPECIFIED
	reasonSet := r.GetNewStatusReason() != ledgerv1.StatusReason_STATUS_REASON_UNSPECIFIED
	if statusSet != reasonSet {
		return p, invalid("new_status_reason", "set new_status and new_status_reason together")
	}
	if statusSet {
		st, ok := accountStatuses[r.GetNewStatus()]
		if !ok {
			return p, invalid("new_status", "is not a known status")
		}
		reason, ok := statusReasons[r.GetNewStatusReason()]
		if !ok {
			return p, invalid("new_status_reason", "is not a known reason")
		}
		if (st == sqlcgen.LedgerAccountStatusActive) != (reason == sqlcgen.LedgerStatusReasonNone) {
			return p, invalid("new_status_reason", "must be NONE exactly when new_status is ACTIVE")
		}
		p.Status = sqlcgen.NullLedgerAccountStatus{LedgerAccountStatus: st, Valid: true}
		p.Reason = sqlcgen.NullLedgerStatusReason{LedgerStatusReason: reason, Valid: true}
	}
	if r.GetNewBalanceLimit() != ledgerv1.BalanceLimit_BALANCE_LIMIT_UNSPECIFIED {
		l, ok := balanceLimits[r.GetNewBalanceLimit()]
		if !ok {
			return p, invalid("new_balance_limit", "is not a known limit")
		}
		p.BalanceLimit = sqlcgen.NullLedgerBalanceLimit{LedgerBalanceLimit: l, Valid: true}
	}
	if r.NewOverdraftLimitMinor != nil {
		if r.GetNewOverdraftLimitMinor() < 0 {
			return p, invalid("new_overdraft_limit_minor", "must not be negative")
		}
		p.OverdraftLimit = pgtype.Int8{Int64: r.GetNewOverdraftLimitMinor(), Valid: true}
	}
	if !p.Status.Valid && !p.BalanceLimit.Valid && !p.OverdraftLimit.Valid {
		return p, invalid("new_status", "the request changes nothing")
	}
	return p, nil
}

func pageSize(n int32) (int32, error) {
	switch {
	case n < 0:
		return 0, invalid("page_size", "must not be negative")
	case n == 0:
		return defaultPageSize, nil
	case n > maxPageSize:
		return maxPageSize, nil
	}
	return n, nil
}
