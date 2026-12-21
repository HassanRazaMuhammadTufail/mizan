package service

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
)

// longName is an invented 180-character Emirati-style legal name: a chain
// of patronymics and three family names, 16 tokens for screening.
const longName = "Mohammed bin Khalifah bin Sultan bin Hamdan bin Saeed bin Rashid bin Maktoum bin Butti bin " +
	"Suhail bin Obaidallah bin Theyaab bin Zayed bin Humaid Al Mazrouei Al Mansoori Al Dhaheri"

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
			!strings.Contains(details, `"outcome": "disclosed"`) || !strings.Contains(details, `"name_truncated": false`) {
			t.Fatalf("audit row: %s %s %s", subject, actor, details)
		}
	})

	// Issue #168: a legal name over 140 characters (customers accepts 200)
	// is shortened for the payment message by iso20022.TruncateName; the
	// stored name is untouched and the audit row says it was shortened.
	t.Run("a name over 140 characters is shortened for the rail only", func(t *testing.T) {
		long := makePerson(41, "Hamdan", "Mazrouei")
		long.name = longName
		r, err := e.client.CreateCustomer(e.customerAs("sub-orig-long"), long.request("orig-long"))
		if err != nil {
			t.Fatal(err)
		}
		lid := uuid.MustParse(r.GetCustomer().GetId())
		if _, err := e.submit("orig-kyc-long", lid, inYears(3)); err != nil {
			t.Fatal(err)
		}
		pid := uuid.New()
		o, err := e.client.GetPaymentOriginator(payments, &customersv1.GetPaymentOriginatorRequest{
			CustomerId: lid.String(), LedgerAccountId: e.accountOf(t, lid).String(), PaymentId: pid.String()})
		if err != nil {
			t.Fatal(err)
		}
		want, _ := iso20022.TruncateName(long.name)
		if n := utf8.RuneCountInString(o.GetFullName()); o.GetFullName() != want || n > 140 || n < 100 ||
			!strings.HasPrefix(long.name, o.GetFullName()+" ") {
			t.Fatalf("originator name %q (%d)", o.GetFullName(), n)
		}
		var stored, details string
		if err := e.d.Super.QueryRow(ctx, `SELECT full_name FROM customers.customers WHERE id = $1`, lid).Scan(&stored); err != nil ||
			stored != long.name {
			t.Fatalf("stored name changed: %q %v", stored, err)
		}
		if err := e.d.Super.QueryRow(ctx, `SELECT details::text FROM customers.audit_log
			WHERE action = 'pii.payment_originator' AND details->>'payment_id' = $1`, pid.String()).Scan(&details); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(details, `"name_truncated": true`) || !strings.Contains(details, `"outcome": "disclosed"`) ||
			strings.Contains(details, "Khalifah") {
			t.Fatalf("audit row: %s", details)
		}
		if leaks := e.logs.Leaks(long.name, o.GetFullName()); leaks != nil {
			t.Errorf("logs contain the name: %v", leaks)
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
		// A customer actor naming another customer: refused before any read,
		// answered as for an unknown customer, and audited once (issue #169).
		_, unknownErr := get(e.as(Payments, "customer:sub-orig"), uuid.New(), otherAcct)
		if audits("actor_mismatch") != 1 {
			t.Fatalf("a customer actor's unknown id: %d mismatch rows", audits("actor_mismatch"))
		}
		_, err = get(e.as(Payments, "customer:sub-orig"), other, otherAcct)
		if customerserr.Reason(err) != "CUSTOMER_NOT_FOUND" || audits("customer_not_found") != 1 || audits("actor_mismatch") != 2 ||
			status.Code(err) != status.Code(unknownErr) || err.Error() != unknownErr.Error() {
			t.Fatalf("foreign customer actor: %v (unknown: %v)", err, unknownErr)
		}
		var subject string
		if err := e.d.Super.QueryRow(ctx, `SELECT subject FROM customers.audit_log WHERE action = 'pii.payment_originator'
			AND details->>'outcome' = 'actor_mismatch' AND actor = 'customer:sub-orig' AND subject = $1`, other.String()).Scan(&subject); err != nil {
			t.Fatalf("mismatch audit row: %v", err)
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
