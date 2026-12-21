package service

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

func wantReason(t *testing.T, err error, code codes.Code, reason paymentsv1.ErrorReason) {
	t.Helper()
	if status.Code(err) != code || paymentserr.Reason(err) != paymentserr.ReasonName(reason) {
		t.Fatalf("got %v (reason %q), want %s %s", err, paymentserr.Reason(err), code, paymentserr.ReasonName(reason))
	}
}

func TestPolicyCoversEveryRPC(t *testing.T) {
	p := PaymentsPolicy()
	for _, m := range paymentsv1.PaymentService_ServiceDesc.Methods {
		full := "/" + paymentsv1.PaymentService_ServiceDesc.ServiceName + "/" + m.MethodName
		if _, ok := p[full]; !ok {
			t.Errorf("no policy row for %s", full)
		}
	}
	for _, c := range []struct {
		method, svc string
		want        bool
	}{
		{paymentsv1.PaymentService_CreateInternalTransfer_FullMethodName, API, true},
		{paymentsv1.PaymentService_CreateInternalTransfer_FullMethodName, Prove, true},
		{paymentsv1.PaymentService_CreateInternalTransfer_FullMethodName, Console, false},
		{paymentsv1.PaymentService_CreateInternalTransfer_FullMethodName, "customers", false},
		{paymentsv1.PaymentService_CreateInternalTransfer_FullMethodName, "payments", false},
		{paymentsv1.PaymentService_GetPayment_FullMethodName, Console, true},
		{paymentsv1.PaymentService_GetPayment_FullMethodName, StaffAPI, true},
		{paymentsv1.PaymentService_ListPayments_FullMethodName, StaffAPI, true},
		{paymentsv1.PaymentService_ListPayees_FullMethodName, StaffAPI, false},
		{paymentsv1.PaymentService_AddPayee_FullMethodName, StaffAPI, false},
		{paymentsv1.PaymentService_CreateOutboundPayment_FullMethodName, StaffAPI, false},
		{paymentsv1.PaymentService_CreateInternalTransfer_FullMethodName, StaffAPI, false},
		{paymentsv1.PaymentService_ListPayments_FullMethodName, "aml", false},
		{paymentsv1.PaymentService_ListPaymentsForReconciliation_FullMethodName, Recon, true},
		{paymentsv1.PaymentService_ListPaymentsForReconciliation_FullMethodName, API, false},
		{paymentsv1.PaymentService_ListPaymentsForReconciliation_FullMethodName, Console, false},
		{paymentsv1.PaymentService_ListPaymentsForReconciliation_FullMethodName, Prove, false},
		{paymentsv1.PaymentService_ListPaymentsForReconciliation_FullMethodName, "staffapi", false},
		{paymentsv1.PaymentService_GetPayment_FullMethodName, Recon, false},
		{paymentsv1.PaymentService_ListPayments_FullMethodName, Recon, false},
		{"/mizan.payments.v1.PaymentService/Unknown", Prove, false},
	} {
		if got := p.Allows(c.method, c.svc); got != c.want {
			t.Errorf("%s by %s: %v, want %v", c.method, c.svc, got, c.want)
		}
	}
}

func TestIdentity(t *testing.T) {
	in := func(kv ...string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.Pairs(kv...))
	}
	c, err := MetadataIdentity{}.Identity(in(ServiceHeader, API, ActorHeader, "customer:"+uuid.NewString(), ClientIDHeader, "mobile-app"))
	if err != nil || c.ClientID != "mobile-app" {
		t.Fatalf("%+v %v", c, err)
	}
	_, err = MetadataIdentity{}.Identity(in(ServiceHeader, API, ActorHeader, "customer:x"))
	wantReason(t, err, codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)
	c, err = MetadataIdentity{}.Identity(in(ServiceHeader, Prove, ActorHeader, "system:prove", ClientIDHeader, "ignored"))
	if err != nil || c.ClientID != Prove {
		t.Fatalf("other services' keys are scoped to the service: %+v %v", c, err)
	}
	_, err = MetadataIdentity{}.Identity(in(ServiceHeader, Prove, ActorHeader, "bob"))
	wantReason(t, err, codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)
}

// resolver is a Customers that only resolves customer actors: subject to
// customer, or err for every subject.
type resolver struct {
	Customers
	bound map[string]uuid.UUID
	err   error
	calls int
}

func (r *resolver) ResolveActor(_ context.Context, actor string) (uuid.UUID, error) {
	r.calls++
	if r.err != nil {
		return uuid.Nil, r.err
	}
	if id, ok := r.bound[actor]; ok {
		return id, nil
	}
	return uuid.Nil, customerserr.New(codes.NotFound, customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND, "no such customer")
}

func TestActFor(t *testing.T) {
	cust, other := uuid.New(), uuid.New()
	caller := func(svc, actor string) Caller { return Caller{Identity: db.Identity{Service: svc, Actor: actor}} }
	r := &resolver{bound: map[string]uuid.UUID{"customer:sub-alice": cust}}
	s := &Service{customers: r, log: slog.New(slog.DiscardHandler)}
	ctx := context.Background()

	// The subject is resolved, never compared with the id.
	if err := s.actFor(ctx, caller(API, "customer:sub-alice"), cust); err != nil {
		t.Fatal(err)
	}
	wantReason(t, s.actFor(ctx, caller(API, "customer:sub-alice"), other), codes.PermissionDenied,
		paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH)
	// The pre-#123 assumption, customer:<customer id>, is just an unbound
	// subject: NOT_FOUND, never a match.
	wantReason(t, s.actFor(ctx, caller(API, "customer:"+cust.String()), cust), codes.NotFound,
		paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND)
	wantReason(t, s.actFor(ctx, caller(API, "user:staff1"), cust), codes.PermissionDenied,
		paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH)
	calls := r.calls
	if err := s.actFor(ctx, caller(Console, "user:staff1"), cust); err != nil {
		t.Fatal(err)
	}
	if err := s.actFor(ctx, caller(Prove, "system:prove"), cust); err != nil {
		t.Fatal(err)
	}
	if r.calls != calls {
		t.Fatal("staff and job actors were resolved")
	}

	// customers down: UNAVAILABLE, retryable.
	s.customers = &resolver{err: status.Error(codes.Unavailable, "down")}
	wantReason(t, s.actFor(ctx, caller(API, "customer:sub-alice"), cust), codes.Unavailable,
		paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
}

func validTransfer() *paymentsv1.CreateInternalTransferRequest {
	return &paymentsv1.CreateInternalTransferRequest{
		IdempotencyKey: "k-1", CustomerId: uuid.NewString(), DebtorAccountId: uuid.NewString(),
		Creditor:    &paymentsv1.CreateInternalTransferRequest_CreditorAccountId{CreditorAccountId: uuid.NewString()},
		AmountMinor: 100, Currency: "AED", Reference: "rent",
	}
}

func TestValidateTransfer(t *testing.T) {
	if _, err := validateTransfer(validTransfer()); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(r *paymentsv1.CreateInternalTransferRequest){
		"idempotency_key":   func(r *paymentsv1.CreateInternalTransferRequest) { r.IdempotencyKey = "bad key" },
		"customer_id":       func(r *paymentsv1.CreateInternalTransferRequest) { r.CustomerId = "x" },
		"debtor_account_id": func(r *paymentsv1.CreateInternalTransferRequest) { r.DebtorAccountId = "" },
		"creditor":          func(r *paymentsv1.CreateInternalTransferRequest) { r.Creditor = nil },
		"creditor_account_id": func(r *paymentsv1.CreateInternalTransferRequest) {
			r.Creditor = &paymentsv1.CreateInternalTransferRequest_CreditorAccountId{CreditorAccountId: r.DebtorAccountId}
		},
		"amount_minor": func(r *paymentsv1.CreateInternalTransferRequest) { r.AmountMinor = 0 },
		"currency":     func(r *paymentsv1.CreateInternalTransferRequest) { r.Currency = "aed" },
		"reference":    func(r *paymentsv1.CreateInternalTransferRequest) { r.Reference = "line\nbreak" },
		"creditor_iban": func(r *paymentsv1.CreateInternalTransferRequest) {
			r.Creditor = &paymentsv1.CreateInternalTransferRequest_CreditorIban{CreditorIban: "AE00"}
		},
	} {
		r := validTransfer()
		mut(r)
		_, err := validateTransfer(r)
		wantReason(t, err, codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_INVALID_REQUEST)
		if got := paymentserr.Info(err).GetMetadata()["field"]; got != name {
			t.Errorf("%s: field %q", name, got)
		}
	}
	r := validTransfer()
	other, err := iban.New("AE", "033", "1234567890123456")
	if err != nil {
		t.Fatal(err)
	}
	r.Creditor = &paymentsv1.CreateInternalTransferRequest_CreditorIban{CreditorIban: other.Electronic()}
	_, err = validateTransfer(r)
	wantReason(t, err, codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_NOT_A_MIZAN_IBAN)
	mizan, err := iban.New("AE", iban.MizanBankCode, "0000001000000001")
	if err != nil {
		t.Fatal(err)
	}
	r.Creditor = &paymentsv1.CreateInternalTransferRequest_CreditorIban{CreditorIban: mizan.Electronic()}
	_, err = validateTransfer(r)
	wantReason(t, err, codes.Unimplemented, paymentsv1.ErrorReason_ERROR_REASON_CREDITOR_IBAN_NOT_SUPPORTED)
}

func TestRequestHashIgnoresOnlyTheKey(t *testing.T) {
	a, b := validTransfer(), validTransfer()
	b.IdempotencyKey = "other"
	b.CustomerId, b.DebtorAccountId, b.Creditor = a.CustomerId, a.DebtorAccountId, a.Creditor
	ha, _ := requestHash(a)
	hb, _ := requestHash(b)
	if string(ha) != string(hb) {
		t.Fatal("the key changed the hash")
	}
	b.AmountMinor++
	if hb, _ = requestHash(b); string(ha) == string(hb) {
		t.Fatal("the amount did not change the hash")
	}
}

func TestPageToken(t *testing.T) {
	c := store.PageCursor{CreatedAt: time.Date(2026, 12, 21, 10, 0, 0, 123456000, time.UTC), ID: uuid.New()}
	got, err := decodePageToken(encodePageToken(c))
	if err != nil || !got.CreatedAt.Equal(c.CreatedAt) || got.ID != c.ID {
		t.Fatalf("%+v %v", got, err)
	}
	for _, bad := range []string{"!!", "bm90LWEtdG9rZW4", encodePageToken(store.PageCursor{})} {
		_, err := decodePageToken(bad)
		wantReason(t, err, codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_INVALID_REQUEST)
	}
}

func TestLimitsIn(t *testing.T) {
	r := &customersv1.GetCustomerLimitsResponse{Limits: []*customersv1.Limit{
		{Kind: customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, Currency: "AED", AmountMinor: 1},
		{Kind: customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW, Currency: "AED", AmountMinor: 2},
		{Kind: customersv1.LimitKind_LIMIT_KIND_MONTHLY_OUTFLOW, Currency: "AED", AmountMinor: 3},
		{Kind: customersv1.LimitKind_LIMIT_KIND_MAX_BALANCE, Currency: "AED", AmountMinor: 4},
	}}
	if l, ok := limitsIn(r, "AED"); !ok || l != (store.Limits{Single: 1, Daily: 2, Monthly: 3}) {
		t.Fatalf("%+v %v", l, ok)
	}
	if _, ok := limitsIn(r, "USD"); ok {
		t.Fatal("limits in a currency with none")
	}
}

func TestLedgerRefusals(t *testing.T) {
	for reason, want := range map[ledgerv1.ErrorReason]string{
		ledgerv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS: "insufficient_funds",
		ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE: "account_not_active",
		ledgerv1.ErrorReason_ERROR_REASON_CURRENCY_MISMATCH:  "currency_mismatch",
		ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND:  "account_not_found",
	} {
		r := ledgerRefusal(ledgererr.New(codes.FailedPrecondition, reason, "x"))
		if r == nil || r.reason != want {
			t.Errorf("%s: %+v", reason, r)
		}
	}
	// Anything else is not a refusal of the payment: it stays open.
	for _, reason := range []ledgerv1.ErrorReason{ledgerv1.ErrorReason_ERROR_REASON_DAY_CLOSING,
		ledgerv1.ErrorReason_ERROR_REASON_CODE_NOT_ALLOWED, ledgerv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED} {
		if r := ledgerRefusal(ledgererr.New(codes.Unavailable, reason, "x")); r != nil {
			t.Errorf("%s refused the payment", reason)
		}
	}
}

func TestCheckDebtor(t *testing.T) {
	acct := uuid.New()
	p := store.Payment{Currency: "AED", DebtorAccountID: pgUUID(acct)}
	ok := &customersv1.GetKycStatusResponse{State: customersv1.KycState_KYC_STATE_VERIFIED,
		CustomerStatus: customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE,
		Accounts:       []*customersv1.CustomerAccount{{LedgerAccountId: acct.String(), Currency: "AED"}}}
	if r := checkDebtor(ok, p); r != nil {
		t.Fatalf("%+v", r)
	}
	for want, k := range map[string]*customersv1.GetKycStatusResponse{
		"kyc_not_verified":   {State: customersv1.KycState_KYC_STATE_PENDING, CustomerStatus: customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING},
		"customer_suspended": {State: customersv1.KycState_KYC_STATE_VERIFIED, CustomerStatus: customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED},
		"customer_closed":    {State: customersv1.KycState_KYC_STATE_VERIFIED, CustomerStatus: customersv1.CustomerStatus_CUSTOMER_STATUS_CLOSED},
		"debtor_account_not_found": {State: customersv1.KycState_KYC_STATE_VERIFIED,
			CustomerStatus: customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE},
	} {
		if r := checkDebtor(k, p); r == nil || r.reason != want {
			t.Errorf("%s: %+v", want, r)
		}
	}
}
