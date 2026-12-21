package customerserr

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

func TestFromPg(t *testing.T) {
	for _, tc := range []struct {
		pe     db.PgError
		code   codes.Code
		reason string
	}{
		{db.PgError{Code: "MC001"}, codes.FailedPrecondition, "KYC_TRANSITION_NOT_ALLOWED"},
		{db.PgError{Code: "MC002"}, codes.FailedPrecondition, "STATUS_TRANSITION_NOT_ALLOWED"},
		{db.PgError{Code: "MC003"}, codes.Unauthenticated, "IDENTITY_MISSING"},
		{db.PgError{Code: "MC004"}, codes.FailedPrecondition, "SCREENING_CASE_STATE_NOT_ALLOWED"},
		{db.PgError{Code: "23505", Constraint: "screening_one_live_case"}, codes.FailedPrecondition, "SCREENING_CASE_STATE_NOT_ALLOWED"},
		{db.PgError{Code: "23514", Constraint: "case_approver_is_second_person"}, codes.PermissionDenied, "SAME_MAKER_AND_CHECKER"},
		{db.PgError{Code: "23505", Constraint: "customers_emirates_id_index_key"}, codes.AlreadyExists, "DUPLICATE_EMIRATES_ID"},
		{db.PgError{Code: "23505", Constraint: "kyc_one_open_per_customer"}, codes.FailedPrecondition, "KYC_ALREADY_OPEN"},
		{db.PgError{Code: "23514", Constraint: "customers_email_check"}, codes.InvalidArgument, "INVALID_REQUEST"},
		{db.PgError{Code: "MC005"}, codes.FailedPrecondition, "CHANGE_REQUEST_STATE_NOT_ALLOWED"},
		{db.PgError{Code: "MC006"}, codes.FailedPrecondition, "CHANGE_REQUEST_EXPIRED"},
		{db.PgError{Code: "MC007"}, codes.FailedPrecondition, "CHANGE_NOT_ALLOWED"},
		{db.PgError{Code: "23514", Constraint: "change_checker_is_second_person"}, codes.PermissionDenied, "SAME_MAKER_AND_CHECKER"},
		{db.PgError{Code: "23505", Constraint: "change_one_pending"}, codes.FailedPrecondition, "CHANGE_ALREADY_PENDING"},
		{db.PgError{Code: "42501"}, codes.Internal, "INTERNAL"},
	} {
		err := FromPg(tc.pe)
		if status.Code(err) != tc.code || Reason(err) != tc.reason {
			t.Errorf("%+v: got %v %q, want %v %q", tc.pe, status.Code(err), Reason(err), tc.code, tc.reason)
		}
	}
}

func TestFromPgNeverEchoesTheDatabaseMessage(t *testing.T) {
	err := FromPg(db.PgError{Code: "23514", Message: `new row violates check: Failing row contains (Mariam)`})
	if s := status.Convert(err).Message(); s != "invalid request" {
		t.Fatalf("message %q", s)
	}
}
