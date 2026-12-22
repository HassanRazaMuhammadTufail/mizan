package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
)

// unknownMizanIBAN is a valid IBAN with Mizan's bank code that no account
// has: account numbers come from a sequence that starts low.
func unknownMizanIBAN(t *testing.T) string {
	t.Helper()
	ib, err := iban.New("AE", iban.MizanBankCode, "9999999999999001")
	if err != nil {
		t.Fatal(err)
	}
	return ib.Electronic()
}

// TestResolveAccount: the account and customer behind a Mizan IBAN, for
// payments alone, audited with ids and an outcome, the IBAN nowhere but in
// the request.
func TestResolveAccount(t *testing.T) {
	e := newKycEnv(t)
	ctx := context.Background()
	cid := e.newCustomer(t)
	if _, err := e.submit("resolve-kyc", cid, inYears(3)); err != nil {
		t.Fatal(err)
	}
	acct, ib := e.accountOf(t, cid), e.ibanOf(t, cid)
	parsed, err := iban.Parse(ib)
	if err != nil {
		t.Fatal(err)
	}
	unknown := unknownMizanIBAN(t)
	rail := e.as(Payments, "system:rail")
	resolve := func(ctx context.Context, v string) (*customersv1.ResolveAccountResponse, error) {
		return e.client.ResolveAccount(ctx, &customersv1.ResolveAccountRequest{Iban: v})
	}
	audits := func(outcome string) int {
		return countWhere(ctx, t, e, `SELECT count(*) FROM customers.audit_log WHERE action = 'pii.account_resolved'
			AND details->>'purpose' = 'account_resolution' AND details->>'outcome' = $1`, outcome)
	}
	var refusals []error

	t.Run("the account, its customer and their status, audited", func(t *testing.T) {
		for i, v := range []string{ib, strings.ToLower(parsed.String())} { // electronic, and printed in lower case
			r, err := resolve(rail, v)
			if err != nil {
				t.Fatal(err)
			}
			a := r.GetAccount()
			if r.GetCustomerId() != cid.String() || a.GetLedgerAccountId() != acct.String() || a.GetIbanMasked() != parsed.Masked() ||
				a.GetCurrency() != "AED" || a.GetProductCode() != "current" ||
				r.GetCustomerStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE {
				t.Fatalf("resolved %v", r)
			}
			if strings.Contains(fmt.Sprint(r), ib) {
				t.Fatal("the answer carries the full IBAN")
			}
			if audits("resolved") != i+1 {
				t.Fatalf("%d audit rows", audits("resolved"))
			}
		}
		var subject, service, actor, details string
		if err := e.d.Super.QueryRow(ctx, `SELECT subject, service, actor, details::text FROM customers.audit_log
			WHERE action = 'pii.account_resolved' LIMIT 1`).Scan(&subject, &service, &actor, &details); err != nil {
			t.Fatal(err)
		}
		if subject != cid.String() || service != Payments || actor != "system:rail" || !strings.Contains(details, acct.String()) {
			t.Fatalf("audit row: %s %s %s %s", subject, service, actor, details)
		}
	})

	t.Run("no account has the IBAN: NOT_FOUND, audited without it", func(t *testing.T) {
		other, err := iban.New("AE", "033", "0000000000004711") // another bank's
		if err != nil {
			t.Fatal(err)
		}
		for i, v := range []string{unknown, other.Electronic()} {
			_, err := resolve(rail, v)
			if status.Code(err) != codes.NotFound || customerserr.Reason(err) != "ACCOUNT_NOT_FOUND" || audits("account_not_found") != i+1 {
				t.Fatalf("%v, %d audit rows", err, audits("account_not_found"))
			}
			refusals = append(refusals, err)
		}
	})

	t.Run("an invalid IBAN is refused before any read", func(t *testing.T) {
		before := audits("resolved") + audits("account_not_found")
		wrongCheck := "AE00" + ib[4:]
		for _, v := range []string{"", "AE07", wrongCheck, ib + "0", ib[:22] + "X", "%' OR 1=1 --"} {
			_, err := resolve(rail, v)
			if status.Code(err) != codes.InvalidArgument || customerserr.Reason(err) != "INVALID_REQUEST" {
				t.Fatalf("%v", err)
			}
			refusals = append(refusals, err)
		}
		if after := audits("resolved") + audits("account_not_found"); after != before {
			t.Fatalf("an invalid IBAN was looked up: %d audit rows, want %d", after, before)
		}
	})

	t.Run("payments' jobs only", func(t *testing.T) {
		for _, svc := range []string{Console, StaffAPI, Onboarding, Prove, AML} {
			if _, err := resolve(e.as(svc, "system:x"), ib); customerserr.Reason(err) != "RPC_NOT_ALLOWED" {
				t.Fatalf("%s: %v", svc, err)
			}
		}
		// Relayed by payments, a customer still may not ask whose an IBAN is.
		_, err := resolve(e.as(Payments, "customer:sub-curious"), ib)
		if status.Code(err) != codes.PermissionDenied || customerserr.Reason(err) != "RPC_NOT_ALLOWED" {
			t.Fatalf("customer actor: %v", err)
		}
	})

	t.Run("a suspended or closed customer is found, with that status", func(t *testing.T) {
		for db, want := range map[string]customersv1.CustomerStatus{
			"suspended": customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED,
			"closed":    customersv1.CustomerStatus_CUSTOMER_STATUS_CLOSED,
		} {
			victim := e.newCustomer(t)
			if _, err := e.submit("resolve-kyc-"+db, victim, inYears(3)); err != nil {
				t.Fatal(err)
			}
			if _, err := e.d.Super.Exec(ctx, `UPDATE customers.customers SET status = $2::customers.customer_status WHERE id = $1`, victim, db); err != nil {
				t.Fatal(err)
			}
			r, err := resolve(rail, e.ibanOf(t, victim))
			if err != nil || r.GetCustomerStatus() != want || r.GetCustomerId() != victim.String() {
				t.Fatalf("%s: %v %v", db, r, err)
			}
		}
	})

	// The IBANs asked about are in no log line, audit row or error.
	forms := append(ibanForms(ib), ibanForms(unknown)...)
	if leaks := e.logs.Leaks(forms...); leaks != nil {
		t.Errorf("logs contain an IBAN: %v", leaks)
	}
	var auditText string
	if err := e.d.Super.QueryRow(ctx, `SELECT string_agg(subject || details::text, ' ') FROM customers.audit_log`).Scan(&auditText); err != nil {
		t.Fatal(err)
	}
	for _, f := range forms {
		if strings.Contains(auditText, f) {
			t.Error("the audit log contains an IBAN")
		}
		for _, err := range refusals {
			if strings.Contains(fmt.Sprintf("%v %v", err, status.Convert(err).Details()), f) {
				t.Errorf("an error contains an IBAN: %s", customerserr.Reason(err))
			}
		}
	}
}
