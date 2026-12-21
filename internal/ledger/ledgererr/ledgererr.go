// Package ledgererr turns the ledger database's errors into the gRPC statuses
// the ledger API promises (docs/design/ledger-api.md, decision 4). Every
// status carries a google.rpc.ErrorInfo whose reason is a
// ledgerv1.ErrorReason name and whose domain is "ledger.mizan", so callers
// branch on the reason and never on message text.
package ledgererr

import (
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Domain is the ErrorInfo domain on every error the ledger returns.
const Domain = "ledger.mizan"

type mapping struct {
	code   codes.Code
	reason ledgerv1.ErrorReason
}

// byErrcode maps the ledger's own SQLSTATEs, raised by the triggers and
// functions in migrations/ledger: ML001 to ML017 in 00001, ML018 to ML023 in
// 00003.
var byErrcode = map[string]mapping{
	"ML001": {codes.InvalidArgument, ledgerv1.ErrorReason_ERROR_REASON_UNBALANCED},                 // debits differ from credits in a currency
	"ML002": {codes.InvalidArgument, ledgerv1.ErrorReason_ERROR_REASON_UNBALANCED},                 // fewer than two entries
	"ML003": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_AMOUNT_EXCEEDS_HOLD},     // settle above the hold
	"ML004": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_OPEN},           // target is not a hold
	"ML005": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_OPEN},           // hold expired
	"ML006": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_NOT_REVERSIBLE},          // reversing non-posted money
	"ML007": {codes.Internal, ledgerv1.ErrorReason_ERROR_REASON_INTERNAL},                          // legs added after the fact: a ledger bug
	"ML008": {codes.Internal, ledgerv1.ErrorReason_ERROR_REASON_INTERNAL},                          // entries on a void: a ledger bug
	"ML009": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE},      // frozen, debit-blocked or closed
	"ML010": {codes.PermissionDenied, ledgerv1.ErrorReason_ERROR_REASON_CODE_NOT_ALLOWED},          // service or kind not allowed for the code
	"ML011": {codes.PermissionDenied, ledgerv1.ErrorReason_ERROR_REASON_CODE_NOT_ALLOWED},          // account class not allowed for the code
	"ML012": {codes.Unavailable, ledgerv1.ErrorReason_ERROR_REASON_DAY_CLOSING},                    // no open business day
	"ML013": {codes.PermissionDenied, ledgerv1.ErrorReason_ERROR_REASON_SAME_MAKER_AND_CHECKER},    // approver is the requester or a system
	"ML014": {codes.Internal, ledgerv1.ErrorReason_ERROR_REASON_INTERNAL},                          // an edit of history was attempted
	"ML015": {codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND},                 // refined below: account or change request
	"ML016": {codes.Internal, ledgerv1.ErrorReason_ERROR_REASON_INTERNAL},                          // deleting an unpublished outbox event
	"ML017": {codes.Unauthenticated, ledgerv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING},           // mizan.service or mizan.actor missing
	"ML018": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_DAY_NOT_OPEN},            // close of a date after the open day
	"ML019": {codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_BUSINESS_DAY_NOT_FOUND},            // close of a date never opened
	"ML020": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_CHANGE_CANCELLED},        // approving a cancelled change
	"ML021": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_CHANGE_EXPIRED},          // approving an expired change
	"ML022": {codes.PermissionDenied, ledgerv1.ErrorReason_ERROR_REASON_NOT_REQUESTER},             // cancel by another service
	"ML023": {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_CHANGE_ALREADY_APPROVED}, // cancelling an approved change
}

// byConstraint maps standard Postgres failures (unique, foreign key, check)
// by the name of the constraint the schema gives them.
var byConstraint = map[string]mapping{
	"idempotency_per_service":                 {codes.AlreadyExists, ledgerv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED},
	"one_resolution_per_pending":              {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_OPEN},
	"transactions_reverses_id_key":            {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_ALREADY_REVERSED},
	"account_change_approvals_pkey":           {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_CHANGE_ALREADY_APPROVED},
	"accounts_code_key":                       {codes.AlreadyExists, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_EXISTS},
	"transactions_pending_id_fkey":            {codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_FOUND},
	"transactions_reverses_id_fkey":           {codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_TRANSACTION_NOT_FOUND},
	"account_change_requests_account_id_fkey": {codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND},
	"entries_account_id_currency_fkey":        {codes.InvalidArgument, ledgerv1.ErrorReason_ERROR_REASON_CURRENCY_MISMATCH}, // (account, currency) not found
	"debits_within_credits":                   {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS},
	"credits_within_debits":                   {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS},
	"closed_accounts_are_empty":               {codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_EMPTY},
	"counterparty_ref_is_masked":              {codes.InvalidArgument, ledgerv1.ErrorReason_ERROR_REASON_INVALID_COUNTERPARTY_REF},
	"transactions_code_fkey":                  {codes.PermissionDenied, ledgerv1.ErrorReason_ERROR_REASON_CODE_NOT_ALLOWED}, // unknown transaction code
	"accounts_currency_fkey":                  {codes.InvalidArgument, ledgerv1.ErrorReason_ERROR_REASON_INVALID_REQUEST},   // unknown ISO 4217 code
}

// SQLSTATE classes with a fixed answer when no constraint name matched.
const (
	sqlstateInsufficientPrivilege = "42501"
	sqlstateCheckViolation        = "23514"
	sqlstateNotNullViolation      = "23502"
	sqlstateStringDataTooLong     = "22001"
	sqlstateInvalidText           = "22P02"
)

// FromPg returns the gRPC status error for a Postgres error. Anything it does
// not recognise becomes INTERNAL with reason INTERNAL; the original message
// is kept for the logs, not exposed beyond the status message.
//
// A unique violation on idempotency_per_service means the key exists. The
// caller must compare request hashes first: the same request is a replay, not
// an error, and only a different request reaches this mapping.
func FromPg(pe db.PgError) error {
	m, ok := lookup(pe)
	if !ok {
		m = mapping{codes.Internal, ledgerv1.ErrorReason_ERROR_REASON_INTERNAL}
	}
	return New(m.code, m.reason, pe.Message)
}

func lookup(pe db.PgError) (mapping, bool) {
	if strings.HasPrefix(pe.Code, "ML") {
		m, ok := byErrcode[pe.Code]
		// ML015 covers both a missing account and a missing change request.
		if ok && pe.Code == "ML015" && strings.HasPrefix(pe.Message, "request ") {
			m.reason = ledgerv1.ErrorReason_ERROR_REASON_CHANGE_NOT_FOUND
		}
		return m, ok
	}
	if m, ok := byConstraint[pe.Constraint]; ok {
		return m, true
	}
	switch pe.Code {
	case sqlstateCheckViolation, sqlstateNotNullViolation, sqlstateStringDataTooLong, sqlstateInvalidText:
		return mapping{codes.InvalidArgument, ledgerv1.ErrorReason_ERROR_REASON_INVALID_REQUEST}, true
	case sqlstateInsufficientPrivilege:
		return mapping{codes.Internal, ledgerv1.ErrorReason_ERROR_REASON_INTERNAL}, true
	}
	return mapping{}, false
}

// New builds a status error with an ErrorInfo detail. The reason string is the
// enum name without its ERROR_REASON_ prefix, for example "INSUFFICIENT_FUNDS".
func New(code codes.Code, reason ledgerv1.ErrorReason, msg string) error {
	st := status.New(code, msg)
	withInfo, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: ReasonName(reason),
		Domain: Domain,
	})
	if err != nil {
		return st.Err()
	}
	return withInfo.Err()
}

// ReasonName is the wire form of a reason: the enum name minus its prefix.
func ReasonName(r ledgerv1.ErrorReason) string {
	return strings.TrimPrefix(r.String(), "ERROR_REASON_")
}

// Reason returns the ErrorInfo reason of err, or "" if it has none.
func Reason(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return ""
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == Domain {
			return info.GetReason()
		}
	}
	return ""
}
