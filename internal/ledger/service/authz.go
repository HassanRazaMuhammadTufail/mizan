package service

import (
	"context"
	"slices"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
)

// AnyService in a Policy row allows every caller whose service the
// CallerFunc establishes, that is, under mTLS, every client with a
// certificate from the CA.
const AnyService = "*"

// Policy maps a full gRPC method name ("/package.Service/Method") to the
// services that may call it. It is deny by default: a method with no row,
// and a service not in a method's row, are refused with PERMISSION_DENIED.
type Policy map[string][]string

// Allows reports whether service may call method.
func (p Policy) Allows(method, service string) bool {
	row, ok := p[method]
	if !ok {
		return false
	}
	return slices.Contains(row, AnyService) || slices.Contains(row, service)
}

// LedgerPolicy is which service may call which RPC of the ledger (ADR-007,
// "Who may do what"). It is the first line; the second is the database,
// which allows each service only its own transaction codes
// (ledger.txn_codes.allowed_services), so payments may call Post but cannot
// post profit_accrual. The product engine's service name is "product" in
// the certificate (scripts/certs.sh), here and in txn_codes.
//
//	RPC                    payments cards customers product  aml statements eod  recon  prove
//	OpenAccount                -        -      x        x      -       -        -     -      x
//	GetAccount                 x        x      x        x      x       x        -     x      x
//	ListEntries                x        -      -        x      x       x        -     x      x
//	Post                       x        x      -        x      -       -        -     x      x
//	CreateHold                 x        x      -        -      -       -        -     -      x
//	SettleHold                 x        x      -        -      -       -        -     -      x
//	VoidHold                   x        x      -        -      -       -        -     -      x
//	Reverse                    x        x      -        -      -       -        -     x      x
//	RequestAccountChange       -        -      x        -      -       -        -     -      x
//	ApproveAccountChange       -        -      x        -      -       -        -     -      x
//	CancelAccountChange        -        -      x        -      -       -        -     -      x
//	GetBusinessDay             -        -      -        x      -       x        x     x      x
//	CloseBusinessDay           -        -      -        -      -       -        x     -      x
//	ListAccounts               -        -      -        -      -       x        x     -      x
//	grpc.health.v1.Health/*    any client with a verified certificate
//	gRPC reflection            the same (registered only with GRPC_REFLECTION=true)
//
// statements is the monthly statement job: read-only, so it can't post even
// if its certificate leaks. eod is the end-of-day orchestrator: it reads and
// closes business days and lists accounts, and cannot post or touch an
// account. recon is reconciliation (P3.9, P8.2): it reads the settlement
// account, its entries and the business day, and posts and reverses
// recon_suspense, which the database allows on settlement and suspense
// accounts only (migration 00005). prove is the test harness and may
// call everything. Any other name (ledger, simulators, a certificate for
// "intruder") gets nothing. Settlement and suspense accounts are opened by
// the product (bank set-up) identity, prove, or a ledger migration (the
// seeded ones and suspense:recon:AED); payments opens no accounts. Adding
// an RPC means adding a row: TestPolicyCoversEveryRPC fails until it is
// there.
func LedgerPolicy() Policy {
	const (
		payments   = "payments"
		cards      = "cards"
		customers  = "customers"
		product    = "product"
		aml        = "aml"
		statements = "statements"
		eod        = "eod"
		recon      = "recon"
		prove      = "prove"
		staffapi   = "staffapi" // the staff API (P6.3): staff reads, actor user:<id>
	)
	return Policy{
		ledgerv1.LedgerService_OpenAccount_FullMethodName:          {customers, product, prove},
		ledgerv1.LedgerService_GetAccount_FullMethodName:           {payments, cards, customers, product, aml, statements, staffapi, recon, prove},
		ledgerv1.LedgerService_ListEntries_FullMethodName:          {payments, product, aml, statements, staffapi, recon, prove},
		ledgerv1.LedgerService_Post_FullMethodName:                 {payments, cards, product, recon, prove},
		ledgerv1.LedgerService_CreateHold_FullMethodName:           {payments, cards, prove},
		ledgerv1.LedgerService_SettleHold_FullMethodName:           {payments, cards, prove},
		ledgerv1.LedgerService_VoidHold_FullMethodName:             {payments, cards, prove},
		ledgerv1.LedgerService_Reverse_FullMethodName:              {payments, cards, recon, prove},
		ledgerv1.LedgerService_RequestAccountChange_FullMethodName: {customers, prove},
		ledgerv1.LedgerService_ApproveAccountChange_FullMethodName: {customers, prove},
		ledgerv1.LedgerService_CancelAccountChange_FullMethodName:  {customers, prove},
		ledgerv1.LedgerService_GetBusinessDay_FullMethodName:       {product, statements, eod, recon, prove},
		ledgerv1.LedgerService_CloseBusinessDay_FullMethodName:     {eod, prove},
		ledgerv1.LedgerService_ListAccounts_FullMethodName:         {statements, eod, prove},

		healthpb.Health_Check_FullMethodName: {AnyService},
		healthpb.Health_List_FullMethodName:  {AnyService},
		healthpb.Health_Watch_FullMethodName: {AnyService},

		reflectionv1.ServerReflection_ServerReflectionInfo_FullMethodName: {AnyService},
		"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo":  {AnyService},
	}
}

// CallerFunc returns the calling service's name, or an UNAUTHENTICATED
// error. CertService (mTLS) and MetadataService (tests) are the two.
type CallerFunc func(ctx context.Context) (string, error)

// AuthorizeUnary refuses a unary call the policy does not allow, before the
// handler runs.
func AuthorizeUnary(p Policy, caller CallerFunc) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := authorize(ctx, p, caller, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// AuthorizeStream is AuthorizeUnary for streaming calls (health Watch,
// reflection).
func AuthorizeStream(p Policy, caller CallerFunc) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := authorize(ss.Context(), p, caller, info.FullMethod); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

func authorize(ctx context.Context, p Policy, caller CallerFunc, method string) error {
	svc, err := caller(ctx)
	if err != nil {
		return err
	}
	if p.Allows(method, svc) {
		return nil
	}
	return permissionDenied(svc, method)
}

// permissionDenied is PERMISSION_DENIED with an ErrorInfo in the ledger's
// domain, naming the service and method so the caller's operator can see
// which row of the policy is missing.
func permissionDenied(svc, method string) error {
	st := status.New(codes.PermissionDenied, "service "+svc+" may not call "+method)
	withInfo, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason:   ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED),
		Domain:   ledgererr.Domain,
		Metadata: map[string]string{"service": svc, "method": method},
	})
	if err != nil {
		return st.Err()
	}
	return withInfo.Err()
}
