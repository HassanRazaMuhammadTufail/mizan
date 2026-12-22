package service

import (
	"context"
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
)

// AnyService in a Policy row allows every caller whose service the
// CallerFunc establishes (under mTLS, any certificate from the CA).
const AnyService = "*"

// Policy maps a full gRPC method name to the services that may call it.
// Deny by default: a method with no row, or a service not in its row, is
// refused with PERMISSION_DENIED (RPC_NOT_ALLOWED).
type Policy map[string][]string

// Allows reports whether service may call method.
func (p Policy) Allows(method, service string) bool {
	row, ok := p[method]
	if !ok {
		return false
	}
	return slices.Contains(row, AnyService) || slices.Contains(row, service)
}

// Caller names, as in each service's certificate CN. onboarding and console
// have no certificate yet (scripts/certs.sh); see docs/design/customers.md.
const (
	Onboarding = "onboarding" // customer-facing onboarding backend, behind Kong
	Console    = "console"    // operations console backend (staff)
	StaffAPI   = "staffapi"   // the staff API (P6.3): the console's backend, acting for a person (user:<id>)
	Payments   = "payments"
	AML        = "aml"
	Prove      = "prove" // the proof harness
)

// CustomersPolicy is which service may call which RPC (ADR-007, "Who may do
// what"). Personal data in full goes only to the console, and every such
// read is audited; payments and AML see KYC state and limits, and payments
// gets one payment's originator (name, IBAN) and the account behind an IBAN,
// each audited per call.
//
//	RPC                 onboarding console payments aml prove
//	CreateCustomer           x         -       -      -    x
//	GetCustomer (masked)     x         x       -      -    x
//	RevealCustomerPii        -         x       -      -    -
//	SubmitKyc                x         -       -      -    x
//	GetKycStatus             x         x       x      x    x
//	GetCustomerLimits        x         x       x      -    x
//	ListScreeningCases       -         x       -      -    -
//	ResolveScreeningMatch    -         x       -      -    -
//	ApproveScreeningDismissal -        x       -      -    -
//	RequestCustomerChange    -         x       -      -    -
//	ApproveCustomerChange    -         x       -      -    -
//	RejectCustomerChange     -         x       -      -    -
//	ListCustomerChanges      -         x       -      -    -
//	ResolveCustomerActor     x         -       x      -    x
//	GetPaymentOriginator     -         -       x      -    -
//	ResolveAccount           -         -       x      -    -
//	grpc.health.v1.Health/*  any client with a verified certificate
//	gRPC reflection          the same (only with GRPC_REFLECTION=true)
//
// Adding an RPC means adding a row: TestPolicyCoversEveryRPC fails until it
// is there.
func CustomersPolicy() Policy {
	return Policy{
		customersv1.CustomerService_CreateCustomer_FullMethodName: {Onboarding, Prove},
		customersv1.CustomerService_GetCustomer_FullMethodName:    {Onboarding, Console, StaffAPI, Prove},
		// Full personal data, by a person (the handler refuses any actor but
		// user:), audited and capped per day (P2.8).
		customersv1.CustomerService_RevealCustomerPii_FullMethodName: {Console},
		customersv1.CustomerService_SubmitKyc_FullMethodName:         {Onboarding, Prove},
		customersv1.CustomerService_GetKycStatus_FullMethodName:      {Onboarding, Console, StaffAPI, Payments, AML, Prove},
		customersv1.CustomerService_GetCustomerLimits_FullMethodName: {Onboarding, Console, StaffAPI, Payments, Prove},

		// Sanctions decisions are staff decisions: only the console, never
		// the proof harness or a customer-facing service.
		customersv1.CustomerService_ListScreeningCases_FullMethodName:        {Console, StaffAPI},
		customersv1.CustomerService_ResolveScreeningMatch_FullMethodName:     {Console, StaffAPI},
		customersv1.CustomerService_ApproveScreeningDismissal_FullMethodName: {Console, StaffAPI},

		// Maker-checker changes (P2.7) are staff decisions too, by people
		// (the handlers refuse a system: actor).
		customersv1.CustomerService_RequestCustomerChange_FullMethodName: {Console, StaffAPI},
		customersv1.CustomerService_ApproveCustomerChange_FullMethodName: {Console, StaffAPI},
		customersv1.CustomerService_RejectCustomerChange_FullMethodName:  {Console, StaffAPI},
		customersv1.CustomerService_ListCustomerChanges_FullMethodName:   {Console, StaffAPI},

		// A customer actor's login subject to their customer id (issue #123):
		// for the services that act for a signed-in customer. The handler
		// refuses any actor but customer:, and resolves only the caller's own.
		customersv1.CustomerService_ResolveCustomerActor_FullMethodName: {Onboarding, Payments, Prove},

		// The originator of an outbound payment, in full (issue #128): the
		// name and IBAN a pacs.008 must carry. Payments alone, audited per
		// call; not even prove, which drives payments instead.
		customersv1.CustomerService_GetPaymentOriginator_FullMethodName: {Payments},

		// The account a Mizan IBAN belongs to, to credit an inbound payment.
		// Payments alone, audited and counted per call; the handler refuses a
		// customer actor.
		customersv1.CustomerService_ResolveAccount_FullMethodName: {Payments},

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
	return customerserr.WithMetadata(codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED,
		"service "+svc+" may not call "+method, map[string]string{"service": svc, "method": method})
}
