package service

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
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

// Caller names, as in each service's certificate CN (scripts/certs.sh).
const (
	// API is the customer-facing API backend behind Kong. It calls as the
	// customer (actor customer:<login subject>, resolved to the customer by
	// the customers service) and forwards the Kong consumer as
	// x-mizan-client-id.
	API = "api"
	// Console is the operations console backend (staff, actor user:<id>).
	Console = "console"
	// StaffAPI is the staff API (P6.3), the console's backend: staff reads,
	// actor user:<id>.
	StaffAPI = "staffapi"
	// Prove is the proof harness.
	Prove = "prove"
	// Recon is reconciliation (cmd/recon and eod's reconcile step). It
	// reads payments through ListPaymentsForReconciliation only.
	Recon = "recon"
)

// PaymentsPolicy is which service may call which RPC (ADR-007, "Who may do
// what"). Money moves only at a customer's request through the api
// service; staff read through the console. Within an allowed RPC, a
// customer actor may only act on and see their own payments
// (CUSTOMER_MISMATCH, PAYMENT_NOT_FOUND).
//
//	RPC                            api  console  prove  recon
//	CreateInternalTransfer          x      -       x      -
//	CreateOutboundPayment           x      -       x      -
//	GetPayment                      x      x       x      -
//	ListPayments                    x      x       x      -
//	AddPayee                        x      -       x      -
//	ListPayees                      x      x       x      -
//	DeletePayee                     x      -       x      -
//	ListPaymentsForReconciliation   -      -       -      x
//	grpc.health.v1.Health/*  any client with a verified certificate
//	gRPC reflection          the same (only with GRPC_REFLECTION=true)
//
// Every other name (ledger, customers, aml, simulators, onboarding) gets
// nothing. Adding an RPC means adding a row: TestPolicyCoversEveryRPC
// fails until it is there.
func PaymentsPolicy() Policy {
	return Policy{
		paymentsv1.PaymentService_CreateInternalTransfer_FullMethodName: {API, Prove},
		paymentsv1.PaymentService_CreateOutboundPayment_FullMethodName:  {API, Prove},
		paymentsv1.PaymentService_GetPayment_FullMethodName:             {API, Console, StaffAPI, Prove},
		paymentsv1.PaymentService_ListPayments_FullMethodName:           {API, Console, StaffAPI, Prove},
		paymentsv1.PaymentService_AddPayee_FullMethodName:               {API, Prove},
		paymentsv1.PaymentService_ListPayees_FullMethodName:             {API, Console, Prove},
		paymentsv1.PaymentService_DeletePayee_FullMethodName:            {API, Prove},
		// Reconciliation only: not even the proof harness, so the one
		// cross-customer bulk read of payments has a single reader.
		paymentsv1.PaymentService_ListPaymentsForReconciliation_FullMethodName: {Recon},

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
	return paymentserr.WithMetadata(codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED,
		"service "+svc+" may not call "+method, map[string]string{"service": svc, "method": method})
}

// actFor refuses a customer actor acting for another customer, and an api
// call that is not a customer's: the api service only ever speaks for the
// signed-in customer. A customer actor's subject is resolved to its customer
// through the customers service first (customerOf); the actor itself is
// never compared with a customer id (issue #123). Staff and job actors of
// the other services are not scoped by customer and cost no call.
func (s *Service) actFor(ctx context.Context, c Caller, customerID uuid.UUID) error {
	if !c.isCustomer() {
		if c.Service == API {
			return errCustomerMismatch()
		}
		return nil
	}
	own, err := s.customerOf(ctx, c)
	if err != nil {
		return err
	}
	if own != customerID {
		return errCustomerMismatch()
	}
	return nil
}

// customerOf returns the customer bound to a customer actor's login
// subject, asked of the customers service: the only place that knows it.
// A subject bound to no customer (not onboarded) is CUSTOMER_NOT_FOUND; a
// customers service that does not answer is UNAVAILABLE, and the caller
// has recorded nothing yet, so the client retries the same request.
func (s *Service) customerOf(ctx context.Context, c Caller) (uuid.UUID, error) {
	own, err := s.customers.ResolveActor(ctx, c.Actor)
	switch {
	case err == nil:
		return own, nil
	case customerserr.Reason(err) == customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND):
		return uuid.Nil, paymentserr.New(codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND,
			"the signed-in customer has no customer record")
	case transient(err):
		s.log.WarnContext(ctx, "customers did not resolve the customer actor", "error", safeError(err))
		return uuid.Nil, errUnavailable("the customers service")
	}
	return uuid.Nil, s.internal(ctx, "resolve customer actor", err)
}

func errCustomerMismatch() error {
	return paymentserr.New(codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH,
		"the actor may not act for this customer")
}
