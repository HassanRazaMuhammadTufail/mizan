package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
)

// errCause is the ErrorInfo metadata "cause" of a customers error.
func errCause(err error) string { return customerserr.Info(err).GetMetadata()["cause"] }

func (e *kycEnv) accountOf(t *testing.T, cid uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.d.Super.QueryRow(context.Background(), `SELECT ledger_account_id FROM customers.customer_accounts WHERE customer_id = $1`, cid).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestGetPaymentOriginator is issue #128: payments' audited read of one
// payment's originator (name, full IBAN, customer reference), and every
// refusal, each with its audit row of ids and an outcome code.
func TestGetPaymentOriginator(t *testing.T) {
	e := newKycEnv(t)
	ctx := context.Background()
	p := makePerson(40, "Shamsa", "Qubaisi")
	r, err := e.client.CreateCustomer(e.customerAs("sub-orig"), p.request("orig-1"))
	if err != nil {
		t.Fatal(err)
	}
	cid := uuid.MustParse(r.GetCustomer().GetId())
	if k, err := e.submit("orig-kyc", cid, inYears(3)); err != nil || len(k.GetAccounts()) != 1 {
		t.Fatalf("kyc %v %v", k, err)
	}
	acct, ib := e.accountOf(t, cid), e.ibanOf(t, cid)
	other := e.newCustomer(t)
	if _, err := e.submit("orig-kyc-other", other, inYears(3)); err != nil {
		t.Fatal(err)
	}
	otherAcct := e.accountOf(t, other)

	get := func(ctx context.Context, c, a uuid.UUID) (*customersv1.GetPaymentOriginatorResponse, error) {
		return e.client.GetPaymentOriginator(ctx, &customersv1.GetPaymentOriginatorRequest{CustomerId: c.String(),
			LedgerAccountId: a.String(), PaymentId: uuid.NewString()})
	}
	payments := e.as(Payments, "system:payments-recovery")
	audits := func(outcome string) int {
		return countWhere(ctx, t, e, `SELECT count(*) FROM customers.audit_log WHERE action = 'pii.payment_originator'
			AND details->>'outcome' = $1 AND details->>'purpose' = 'payment_originator'`, outcome)
	}

	t.Run("the customer's name, full IBAN and reference, audited", func(t *testing.T) {
		pid := uuid.New()
		o, err := e.client.GetPaymentOriginator(e.as(Payments, "customer:sub-orig"), &customersv1.GetPaymentOriginatorRequest{
			CustomerId: cid.String(), LedgerAccountId: acct.String(), PaymentId: pid.String()})
		if err != nil {
			t.Fatal(err)
		}
		if o.GetFullName() != p.name || o.GetIban() != ib || o.GetCustomerReference() != strings.ReplaceAll(cid.String(), "-", "") {
			t.Fatalf("originator = %v", o)
		}
		var subject, details, actor string
		if err := e.d.Super.QueryRow(ctx, `SELECT subject, details::text, actor FROM customers.audit_log
			WHERE action = 'pii.payment_originator' AND details->>'payment_id' = $1`, pid.String()).Scan(&subject, &details, &actor); err != nil {
			t.Fatal(err)
		}
		if subject != cid.String() || actor != "customer:sub-orig" || !strings.Contains(details, acct.String()) ||
			!strings.Contains(details, `"outcome": "disclosed"`) {
			t.Fatalf("audit row: %s %s %s", subject, actor, details)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		before := audits("account_not_found")
		_, err := get(payments, cid, otherAcct)
		if status.Code(err) != codes.NotFound || customerserr.Reason(err) != "ACCOUNT_NOT_FOUND" || audits("account_not_found") != before+1 {
			t.Fatalf("another customer's account: %v", err)
		}
		_, err = get(payments, uuid.New(), acct)
		if customerserr.Reason(err) != "CUSTOMER_NOT_FOUND" || audits("customer_not_found") != 1 {
			t.Fatalf("unknown customer: %v", err)
		}
		// A customer actor naming another customer: refused before any read.
		_, err = get(e.as(Payments, "customer:sub-orig"), other, otherAcct)
		if customerserr.Reason(err) != "CUSTOMER_NOT_FOUND" || audits("customer_not_found") != 1 {
			t.Fatalf("foreign customer actor: %v", err)
		}
		// Only payments may ask.
		for _, svc := range []string{Console, Onboarding, Prove, AML} {
			if _, err := get(e.as(svc, "system:x"), cid, acct); customerserr.Reason(err) != "RPC_NOT_ALLOWED" {
				t.Fatalf("%s: %v", svc, err)
			}
		}
		if _, err := e.client.GetPaymentOriginator(payments, &customersv1.GetPaymentOriginatorRequest{CustomerId: cid.String(),
			LedgerAccountId: acct.String()}); customerserr.Reason(err) != "INVALID_REQUEST" {
			t.Fatalf("no payment id: %v", err)
		}

		// KYC lapsed (the expiry job has not run yet).
		later := time.Now().AddDate(20, 0, 0)
		e.clock.Store(&later)
		_, err = get(payments, cid, acct)
		e.clock.Store(nil)
		if customerserr.Reason(err) != "ORIGINATOR_NOT_ALLOWED" || errCause(err) != "kyc_not_verified" {
			t.Fatalf("lapsed kyc: %v", err)
		}
		set := func(sql string) {
			t.Helper()
			if _, err := e.d.Super.Exec(ctx, sql, other); err != nil {
				t.Fatal(err)
			}
		}
		set(`UPDATE customers.customers SET status = 'suspended' WHERE id = $1`)
		if _, err = get(payments, other, otherAcct); errCause(err) != "customer_suspended" || status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("suspended: %v", err)
		}
		set(`UPDATE customers.customers SET screening_status = 'confirmed_match' WHERE id = $1`)
		if _, err = get(payments, other, otherAcct); errCause(err) != "customer_frozen" {
			t.Fatalf("frozen: %v", err)
		}
		set(`UPDATE customers.customers SET status = 'closed' WHERE id = $1`)
		if _, err = get(payments, other, otherAcct); errCause(err) != "customer_closed" {
			t.Fatalf("closed: %v", err)
		}
		for _, o := range []string{"kyc_not_verified", "customer_suspended", "customer_frozen", "customer_closed"} {
			if audits(o) != 1 {
				t.Errorf("audit rows for %s: %d", o, audits(o))
			}
		}
	})

	if leaks := e.logs.Leaks(append(p.secrets(), ibanForms(ib)...)...); leaks != nil {
		t.Errorf("logs contain the originator's personal data: %v", leaks)
	}
}
