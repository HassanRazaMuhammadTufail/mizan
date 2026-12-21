package ledgererr

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

const schemaGlob = "../../../migrations/ledger/*.sql"

// schemaCodes lists every ML error code the ledger migrations raise.
func schemaCodes(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(schemaGlob)
	if err != nil || len(files) < 3 {
		t.Fatalf("migrations %v: %v", files, err)
	}
	seen := map[string]bool{}
	for _, f := range files {
		sql, err := os.ReadFile(f) //nolint:gosec // a fixed glob in the repository
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`ERRCODE = '(ML\d{3})'`).FindAllStringSubmatch(string(sql), -1) {
			seen[m[1]] = true
		}
	}
	var out []string
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

func TestEveryMLCodeInSchemaIsMapped(t *testing.T) {
	found := schemaCodes(t)
	if len(found) != 23 {
		t.Fatalf("migrations raise %d ML codes %v, want ML001 to ML023", len(found), found)
	}
	for _, c := range found {
		m, ok := byErrcode[c]
		if !ok {
			t.Errorf("%s is raised by the schema but has no mapping", c)
			continue
		}
		err := FromPg(db.PgError{Code: c, Message: "x"})
		if got := status.Code(err); got != m.code {
			t.Errorf("%s: code %v, want %v", c, got, m.code)
		}
		if got := Reason(err); got != ReasonName(m.reason) || got == "UNSPECIFIED" {
			t.Errorf("%s: reason %q", c, got)
		}
	}
	for c := range byErrcode {
		if !contains(found, c) {
			t.Errorf("%s is mapped but the schema never raises it", c)
		}
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestFromPg(t *testing.T) {
	tests := []struct {
		name   string
		pe     db.PgError
		code   codes.Code
		reason string
	}{
		{"insufficient funds", db.PgError{Code: "23514", Constraint: "debits_within_credits"}, codes.FailedPrecondition, "INSUFFICIENT_FUNDS"},
		{"credit limit", db.PgError{Code: "23514", Constraint: "credits_within_debits"}, codes.FailedPrecondition, "INSUFFICIENT_FUNDS"},
		{"closing a non-empty account", db.PgError{Code: "23514", Constraint: "closed_accounts_are_empty"}, codes.FailedPrecondition, "ACCOUNT_NOT_EMPTY"},
		{"unmasked counterparty", db.PgError{Code: "23514", Constraint: "counterparty_ref_is_masked"}, codes.InvalidArgument, "INVALID_COUNTERPARTY_REF"},
		{"unknown transaction code", db.PgError{Code: "23503", Constraint: "transactions_code_fkey"}, codes.PermissionDenied, "CODE_NOT_ALLOWED"},
		{"unknown currency", db.PgError{Code: "23503", Constraint: "accounts_currency_fkey"}, codes.InvalidArgument, "INVALID_REQUEST"},
		{"other check", db.PgError{Code: "23514", Constraint: "whatever"}, codes.InvalidArgument, "INVALID_REQUEST"},
		{"idempotency key", db.PgError{Code: "23505", Constraint: "idempotency_per_service"}, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED"},
		{"hold resolved twice", db.PgError{Code: "23505", Constraint: "one_resolution_per_pending"}, codes.FailedPrecondition, "HOLD_NOT_OPEN"},
		{"reversed twice", db.PgError{Code: "23505", Constraint: "transactions_reverses_id_key"}, codes.FailedPrecondition, "ALREADY_REVERSED"},
		{"approved twice", db.PgError{Code: "23505", Constraint: "account_change_approvals_pkey"}, codes.FailedPrecondition, "CHANGE_ALREADY_APPROVED"},
		{"duplicate account code", db.PgError{Code: "23505", Constraint: "accounts_code_key"}, codes.AlreadyExists, "ACCOUNT_EXISTS"},
		{"unknown hold", db.PgError{Code: "23503", Constraint: "transactions_pending_id_fkey"}, codes.NotFound, "HOLD_NOT_FOUND"},
		{"unknown reversed txn", db.PgError{Code: "23503", Constraint: "transactions_reverses_id_fkey"}, codes.NotFound, "TRANSACTION_NOT_FOUND"},
		{"entry currency", db.PgError{Code: "23503", Constraint: "entries_account_id_currency_fkey"}, codes.InvalidArgument, "CURRENCY_MISMATCH"},
		{"missing account", db.PgError{Code: "ML015", Message: "no account abc"}, codes.NotFound, "ACCOUNT_NOT_FOUND"},
		{"missing change", db.PgError{Code: "ML015", Message: "request abc does not exist or needs no approval"}, codes.NotFound, "CHANGE_NOT_FOUND"},
		{"cancel of an approved change", db.PgError{Code: "ML023", Message: "request abc was already approved"}, codes.FailedPrecondition, "CHANGE_ALREADY_APPROVED"},
		{"cancel of a change needing no approval", db.PgError{Code: "ML015", Message: "request abc does not exist or needs no approval"}, codes.NotFound, "CHANGE_NOT_FOUND"},
		{"close of a later day", db.PgError{Code: "ML018"}, codes.FailedPrecondition, "DAY_NOT_OPEN"},
		{"privilege", db.PgError{Code: "42501"}, codes.Internal, "INTERNAL"},
		{"unknown", db.PgError{Code: "XX000", Message: "boom"}, codes.Internal, "INTERNAL"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := FromPg(tc.pe)
			if got := status.Code(err); got != tc.code {
				t.Errorf("code = %v, want %v", got, tc.code)
			}
			if got := Reason(err); got != tc.reason {
				t.Errorf("reason = %q, want %q", got, tc.reason)
			}
		})
	}
}

// The wire reason is the enum name without its prefix.
func TestReasonNamesMatchEnum(t *testing.T) {
	for v, name := range ledgerv1.ErrorReason_name {
		if v == 0 {
			continue
		}
		if got := ReasonName(ledgerv1.ErrorReason(v)); got == name || got == "" {
			t.Errorf("ReasonName(%d) = %q", v, got)
		}
	}
}
