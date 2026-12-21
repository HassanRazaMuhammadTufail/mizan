// Package customerserr builds the gRPC statuses the customers API promises
// (proto/mizan/customers/v1): every error carries a google.rpc.ErrorInfo with
// domain "customers.mizan" and a customersv1.ErrorReason name as its reason,
// so callers branch on the reason and never on message text. Messages never
// carry personal data.
package customerserr

import (
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Domain is the ErrorInfo domain on every error the customers service returns.
const Domain = "customers.mizan"

type mapping struct {
	code   codes.Code
	reason customersv1.ErrorReason
}

// byErrcode maps the SQLSTATEs raised by migrations/customers.
var byErrcode = map[string]mapping{
	"MC001": {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_KYC_TRANSITION_NOT_ALLOWED},
	"MC002": {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_STATUS_TRANSITION_NOT_ALLOWED},
	"MC003": {codes.Unauthenticated, customersv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING},
	"MC004": {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_SCREENING_CASE_STATE_NOT_ALLOWED},
	"MC005": {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CHANGE_REQUEST_STATE_NOT_ALLOWED},
	"MC006": {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CHANGE_REQUEST_EXPIRED},
	"MC007": {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CHANGE_NOT_ALLOWED},
	"ML017": {codes.Unauthenticated, customersv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING}, // from customers.audit()
	"ML014": {codes.Internal, customersv1.ErrorReason_ERROR_REASON_INTERNAL},                // audit log edit attempted
}

// byConstraint maps unique, foreign key and check failures by the
// constraint names the migration gives them.
var byConstraint = map[string]mapping{
	"customers_idempotency_per_service":  {codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED},
	"kyc_idempotency_per_service":        {codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED},
	"customers_emirates_id_index_key":    {codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_DUPLICATE_EMIRATES_ID},
	"kyc_one_open_per_customer":          {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_KYC_ALREADY_OPEN},
	"kyc_records_customer_id_fkey":       {codes.NotFound, customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND},
	"customer_accounts_customer_id_fkey": {codes.NotFound, customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND},
	"screening_one_live_case":            {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_SCREENING_CASE_STATE_NOT_ALLOWED},
	"case_approver_is_second_person":     {codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_SAME_MAKER_AND_CHECKER},
	"change_checker_is_second_person":    {codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_SAME_MAKER_AND_CHECKER},
	"change_requested_by_person":         {codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED},
	"change_requests_new_tier_fkey":      {codes.InvalidArgument, customersv1.ErrorReason_ERROR_REASON_INVALID_REQUEST},
	"change_one_pending":                 {codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CHANGE_ALREADY_PENDING},
	"change_idempotency_per_service":     {codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED},
}

// FromPg returns the status error for a Postgres error. Anything it does not
// recognise is INTERNAL. The status message is a fixed text per reason, never
// the database's message, which may quote the offending row.
func FromPg(pe db.PgError) error {
	m, ok := byErrcode[pe.Code]
	if !ok {
		m, ok = byConstraint[pe.Constraint]
	}
	if !ok {
		switch pe.Code {
		case "23514", "23502", "22001", "22P02", "22007", "22008":
			m = mapping{codes.InvalidArgument, customersv1.ErrorReason_ERROR_REASON_INVALID_REQUEST}
		default:
			m = mapping{codes.Internal, customersv1.ErrorReason_ERROR_REASON_INTERNAL}
		}
	}
	return New(m.code, m.reason, strings.ToLower(strings.ReplaceAll(ReasonName(m.reason), "_", " ")))
}

// New builds a status error with an ErrorInfo detail. msg must not contain
// personal data.
func New(code codes.Code, reason customersv1.ErrorReason, msg string) error {
	return WithMetadata(code, reason, msg, nil)
}

// WithMetadata is New with ErrorInfo metadata, such as the name of an
// invalid field. Metadata must not contain personal data.
func WithMetadata(code codes.Code, reason customersv1.ErrorReason, msg string, md map[string]string) error {
	st := status.New(code, msg)
	withInfo, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason:   ReasonName(reason),
		Domain:   Domain,
		Metadata: md,
	})
	if err != nil {
		return st.Err()
	}
	return withInfo.Err()
}

// ReasonName is the wire form of a reason: the enum name minus its prefix.
func ReasonName(r customersv1.ErrorReason) string {
	return strings.TrimPrefix(r.String(), "ERROR_REASON_")
}

// Reason returns the customers ErrorInfo reason of err, or "" if it has none.
func Reason(err error) string {
	return Info(err).GetReason()
}

// Info returns the customers ErrorInfo of err, or nil if it has none.
func Info(err error) *errdetails.ErrorInfo {
	st, ok := status.FromError(err)
	if !ok {
		return nil
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == Domain {
			return info
		}
	}
	return nil
}
