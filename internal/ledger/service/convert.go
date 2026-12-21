package service

import (
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
)

// Each proto enum mirrors a database enum; these tables are the one place
// the two are paired. UNSPECIFIED has no database value.

var accountTypes = map[ledgerv1.AccountType]sqlcgen.LedgerAccountType{
	ledgerv1.AccountType_ACCOUNT_TYPE_ASSET:     sqlcgen.LedgerAccountTypeAsset,
	ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY: sqlcgen.LedgerAccountTypeLiability,
	ledgerv1.AccountType_ACCOUNT_TYPE_EQUITY:    sqlcgen.LedgerAccountTypeEquity,
	ledgerv1.AccountType_ACCOUNT_TYPE_REVENUE:   sqlcgen.LedgerAccountTypeRevenue,
	ledgerv1.AccountType_ACCOUNT_TYPE_EXPENSE:   sqlcgen.LedgerAccountTypeExpense,
}

var accountClasses = map[ledgerv1.AccountClass]sqlcgen.LedgerAccountClass{
	ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER:   sqlcgen.LedgerAccountClassCustomer,
	ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT: sqlcgen.LedgerAccountClassSettlement,
	ledgerv1.AccountClass_ACCOUNT_CLASS_INCOME:     sqlcgen.LedgerAccountClassIncome,
	ledgerv1.AccountClass_ACCOUNT_CLASS_EXPENSE:    sqlcgen.LedgerAccountClassExpense,
	ledgerv1.AccountClass_ACCOUNT_CLASS_SUSPENSE:   sqlcgen.LedgerAccountClassSuspense,
	ledgerv1.AccountClass_ACCOUNT_CLASS_CAPITAL:    sqlcgen.LedgerAccountClassCapital,
}

var balanceLimits = map[ledgerv1.BalanceLimit]sqlcgen.LedgerBalanceLimit{
	ledgerv1.BalanceLimit_BALANCE_LIMIT_NONE:                  sqlcgen.LedgerBalanceLimitNone,
	ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS: sqlcgen.LedgerBalanceLimitDebitsWithinCredits,
	ledgerv1.BalanceLimit_BALANCE_LIMIT_CREDITS_WITHIN_DEBITS: sqlcgen.LedgerBalanceLimitCreditsWithinDebits,
}

var accountStatuses = map[ledgerv1.AccountStatus]sqlcgen.LedgerAccountStatus{
	ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE:        sqlcgen.LedgerAccountStatusActive,
	ledgerv1.AccountStatus_ACCOUNT_STATUS_DEBIT_BLOCKED: sqlcgen.LedgerAccountStatusDebitBlocked,
	ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN:        sqlcgen.LedgerAccountStatusFrozen,
	ledgerv1.AccountStatus_ACCOUNT_STATUS_CLOSED:        sqlcgen.LedgerAccountStatusClosed,
}

var statusReasons = map[ledgerv1.StatusReason]sqlcgen.LedgerStatusReason{
	ledgerv1.StatusReason_STATUS_REASON_NONE:             sqlcgen.LedgerStatusReasonNone,
	ledgerv1.StatusReason_STATUS_REASON_KYC_EXPIRED:      sqlcgen.LedgerStatusReasonKycExpired,
	ledgerv1.StatusReason_STATUS_REASON_SANCTIONS:        sqlcgen.LedgerStatusReasonSanctions,
	ledgerv1.StatusReason_STATUS_REASON_FRAUD:            sqlcgen.LedgerStatusReasonFraud,
	ledgerv1.StatusReason_STATUS_REASON_COURT_ORDER:      sqlcgen.LedgerStatusReasonCourtOrder,
	ledgerv1.StatusReason_STATUS_REASON_CUSTOMER_REQUEST: sqlcgen.LedgerStatusReasonCustomerRequest,
	ledgerv1.StatusReason_STATUS_REASON_BANK_DECISION:    sqlcgen.LedgerStatusReasonBankDecision,
}

var txnKinds = map[ledgerv1.TransactionKind]sqlcgen.LedgerTxnKind{
	ledgerv1.TransactionKind_TRANSACTION_KIND_POSTED:       sqlcgen.LedgerTxnKindPosted,
	ledgerv1.TransactionKind_TRANSACTION_KIND_PENDING:      sqlcgen.LedgerTxnKindPending,
	ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING: sqlcgen.LedgerTxnKindPostPending,
	ledgerv1.TransactionKind_TRANSACTION_KIND_VOID_PENDING: sqlcgen.LedgerTxnKindVoidPending,
}

var entrySides = map[ledgerv1.EntrySide]sqlcgen.LedgerEntrySide{
	ledgerv1.EntrySide_ENTRY_SIDE_DEBIT:  sqlcgen.LedgerEntrySideDebit,
	ledgerv1.EntrySide_ENTRY_SIDE_CREDIT: sqlcgen.LedgerEntrySideCredit,
}

// reverse inverts one of the tables above.
func reverse[P comparable, D comparable](m map[P]D) map[D]P {
	out := make(map[D]P, len(m))
	for k, v := range m {
		out[v] = k
	}
	return out
}

var (
	accountTypesPB    = reverse(accountTypes)
	accountClassesPB  = reverse(accountClasses)
	balanceLimitsPB   = reverse(balanceLimits)
	accountStatusesPB = reverse(accountStatuses)
	statusReasonsPB   = reverse(statusReasons)
	txnKindsPB        = reverse(txnKinds)
	entrySidesPB      = reverse(entrySides)
)

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func pgUUID(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: true} }

func uuidString(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuid.UUID(u.Bytes).String()
}

func timestamp(t pgtype.Timestamptz) *timestamppb.Timestamp {
	if !t.Valid {
		return nil
	}
	return timestamppb.New(t.Time)
}

func pbDate(t time.Time) *date.Date {
	return &date.Date{Year: int32(t.Year()), Month: int32(t.Month()), Day: int32(t.Day())} //nolint:gosec // calendar fields fit int32
}

// toAccount builds the API's Account. The view's available balance is posted
// less holds; the API adds the overdraft allowance, which applies only when
// the account has a balance limit.
func toAccount(a sqlcgen.GetAccountRow, asOf time.Time) *ledgerv1.Account {
	available := a.AvailableBalance
	if a.BalanceLimit != sqlcgen.LedgerBalanceLimitNone {
		available += a.OverdraftLimit
	}
	return &ledgerv1.Account{
		Id:                    a.ID.String(),
		Code:                  a.Code,
		Type:                  accountTypesPB[a.Type],
		AccountClass:          accountClassesPB[a.AccountClass],
		Currency:              a.Currency,
		CustomerId:            uuidString(a.CustomerID),
		ProductCode:           a.ProductCode.String,
		BalanceLimit:          balanceLimitsPB[a.BalanceLimit],
		OverdraftLimitMinor:   a.OverdraftLimit,
		IsHot:                 a.IsHot,
		Status:                accountStatusesPB[a.Status],
		StatusReason:          statusReasonsPB[a.StatusReason],
		PostedBalanceMinor:    a.PostedBalance,
		PendingBalanceMinor:   a.PendingBalance,
		AvailableBalanceMinor: available,
		BalanceAsOf:           timestamppb.New(asOf),
		CreatedAt:             timestamp(a.CreatedAt),
	}
}

func toEntry(accountID uuid.UUID, side sqlcgen.LedgerEntrySide, amount int64, currency string) *ledgerv1.Entry {
	return &ledgerv1.Entry{
		AccountId:   accountID.String(),
		Side:        entrySidesPB[side],
		AmountMinor: amount,
		Currency:    currency,
	}
}

// toTransaction builds the API's Transaction from a stored transaction.
func toTransaction(t store.Transaction, replayed bool) *ledgerv1.Transaction {
	out := &ledgerv1.Transaction{
		Id:              t.ID.String(),
		Kind:            txnKindsPB[t.Kind],
		Code:            t.Code,
		Description:     t.Description.String,
		ExternalRef:     t.ExternalRef.String,
		CounterpartyRef: t.CounterpartyRef.String,
		PendingId:       uuidString(t.PendingID),
		ReversesId:      uuidString(t.ReversesID),
		ExpiresAt:       timestamp(t.ExpiresAt),
		EffectiveDate:   pbDate(t.EffectiveDate),
		PostedAt:        timestamp(t.PostedAt),
		Replayed:        replayed,
	}
	for _, e := range t.Entries {
		out.Entries = append(out.Entries, toEntry(e.AccountID, e.Side, e.Amount, e.Currency))
	}
	return out
}

// recorded is the stored form of a transaction the service has just
// written, so a fresh result and a replay are built by the same code and
// look the same.
func recorded(p store.PostParams, posted store.Posted) store.Transaction {
	t := store.Transaction{GetTransactionRow: sqlcgen.GetTransactionRow{
		ID:               p.Txn.ID,
		Kind:             p.Txn.Kind,
		Code:             p.Txn.Code,
		IdempotencyKey:   p.Txn.IdempotencyKey,
		RequestHash:      p.Txn.RequestHash,
		PendingID:        p.Txn.PendingID,
		ExpiresAt:        p.Txn.ExpiresAt,
		ReversesID:       p.Txn.ReversesID,
		Description:      p.Txn.Description,
		ExternalRef:      p.Txn.ExternalRef,
		CounterpartyRef:  p.Txn.CounterpartyRef,
		EffectiveDate:    posted.EffectiveDate,
		PostedAt:         posted.PostedAt,
		InitiatedService: posted.InitiatedService,
		InitiatedActor:   posted.InitiatedActor,
	}}
	for _, l := range p.Legs {
		t.Entries = append(t.Entries, sqlcgen.ListTransactionEntriesRow{
			AccountID: l.AccountID, Currency: l.Currency, Side: l.Side, Amount: l.Amount,
		})
	}
	return t
}

func toAccountChange(c store.AccountChange) *ledgerv1.AccountChange {
	out := &ledgerv1.AccountChange{
		Id:          c.ID.String(),
		AccountId:   c.AccountID.String(),
		Applied:     c.AppliedAtRequest || c.ApprovedAt.Valid,
		RequestedBy: c.RequestedService + "/" + c.RequestedBy,
		RequestedAt: timestamp(c.RequestedAt),
		ApprovedAt:  timestamp(c.ApprovedAt),
		ExpiresAt:   timestamppb.New(c.ExpiresAt),
		CancelledAt: timestamp(c.CancelledAt),
	}
	switch {
	case out.Applied:
		out.State = ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_APPLIED
	case c.CancelledAt.Valid:
		out.State = ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_CANCELLED
		out.CancelledBy = c.CancelledService.String + "/" + c.CancelledBy.String
		out.CancelReason = c.CancelReason.String
	case c.Expired:
		out.State = ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_EXPIRED
	default:
		out.State = ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_PENDING
	}
	if c.NewStatus.Valid {
		out.NewStatus = accountStatusesPB[c.NewStatus.LedgerAccountStatus]
	}
	if c.NewStatusReason.Valid {
		out.NewStatusReason = statusReasonsPB[c.NewStatusReason.LedgerStatusReason]
	}
	if c.NewBalanceLimit.Valid {
		out.NewBalanceLimit = balanceLimitsPB[c.NewBalanceLimit.LedgerBalanceLimit]
	}
	if c.NewOverdraftLimit.Valid {
		v := c.NewOverdraftLimit.Int64
		out.NewOverdraftLimitMinor = &v
	}
	if c.ApprovedBy.Valid {
		out.ApprovedBy = c.ApprovedService.String + "/" + c.ApprovedBy.String
	}
	return out
}
