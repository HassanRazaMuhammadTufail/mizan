package staffapi

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	staffv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/staff/v1"
)

// DefaultBackendTimeout bounds each backend call.
const DefaultBackendTimeout = 10 * time.Second

// maxRequestBytes matches Kong's request-size limit on the staff plane.
const maxRequestBytes = 64 << 10

// Backends are the services the staff API fronts. Each client's connection
// presents the staff API's own certificate.
type Backends struct {
	Customers customersv1.CustomerServiceClient
	Payments  paymentsv1.PaymentServiceClient
	Ledger    ledgerv1.LedgerServiceClient
}

// Server implements staffv1.StaffServiceServer. Every handler runs after
// Guard.Unary has verified the person and their role, and calls one backend
// as the staff API with x-mizan-actor: user:<sub>.
type Server struct {
	staffv1.UnimplementedStaffServiceServer
	b       Backends
	makers  map[customersv1.ChangeKind][]string
	timeout time.Duration
}

// NewServer returns the staff API over b.
func NewServer(b Backends) *Server {
	return &Server{b: b, makers: MakerRoles(), timeout: DefaultBackendTimeout}
}

// SetTimeout sets the per-call backend deadline; zero or less keeps the
// default.
func (s *Server) SetTimeout(d time.Duration) {
	if d > 0 {
		s.timeout = d
	}
}

// ServerOptions configures NewGRPCServer.
type ServerOptions struct {
	// Credentials secure the transport; nil serves plaintext (tests only).
	Credentials credentials.TransportCredentials
	Guard       *Guard
}

// NewGRPCServer registers s behind the guard. There is no gRPC health or
// reflection service: health is on the HTTP port (lifecycle), and an RPC
// that is not in the role table is refused.
func NewGRPCServer(s staffv1.StaffServiceServer, o ServerOptions) *grpc.Server {
	creds := o.Credentials
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	if o.Guard.Logger == nil {
		o.Guard.Logger = slog.Default()
	}
	gs := grpc.NewServer(
		grpc.Creds(creds),
		grpc.MaxRecvMsgSize(maxRequestBytes),
		grpc.ChainUnaryInterceptor(o.Guard.Unary()),
		grpc.ChainStreamInterceptor(o.Guard.Stream()),
	)
	staffv1.RegisterStaffServiceServer(gs, s)
	return gs
}

// outgoing is the context for a backend call: a fresh metadata set (nothing
// from the incoming call is forwarded, the token included) carrying the
// person as the actor and Kong's correlation id, with a deadline.
func (s *Server) outgoing(ctx context.Context) (context.Context, context.CancelFunc, error) {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return nil, nil, errUnauthenticated
	}
	md := metadata.Pairs(ActorHeader, p.Actor())
	if cid := correlationFrom(ctx); cid != "" {
		md.Set(CorrelationHeader, cid)
	}
	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(ctx, md), s.timeout)
	return ctx, cancel, nil
}

// backendError passes a backend's refusal on with its code, message and
// details, so the console can branch on the backend's ErrorInfo reason
// (SAME_MAKER_AND_CHECKER and so on). UNAUTHENTICATED from a backend means
// the staff API's own identity is wrong, not the person's: INTERNAL.
func backendError(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return status.Error(codes.Internal, "internal error")
	}
	switch st.Code() {
	case codes.Unauthenticated, codes.Unknown, codes.Internal, codes.DataLoss:
		return status.Error(codes.Internal, "internal error")
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable:
		return status.Error(st.Code(), "backend unavailable; retry")
	default:
		return st.Err()
	}
}

func required(field, v string) error {
	if v == "" || len(v) > 128 {
		return status.Error(codes.InvalidArgument, field+" is required (at most 128 characters)")
	}
	return nil
}

// call runs one backend call with the outgoing context.
func call[T any](ctx context.Context, s *Server, f func(context.Context) (T, error)) (T, error) {
	var zero T
	octx, cancel, err := s.outgoing(ctx)
	if err != nil {
		return zero, err
	}
	defer cancel()
	out, err := f(octx)
	if err != nil {
		return zero, backendError(err)
	}
	return out, nil
}

// GetCustomer implements staffv1.StaffServiceServer.
func (s *Server) GetCustomer(ctx context.Context, req *staffv1.GetCustomerRequest) (*staffv1.GetCustomerResponse, error) {
	if err := required("customer_id", req.GetCustomerId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*customersv1.GetCustomerResponse, error) {
		return s.b.Customers.GetCustomer(c, &customersv1.GetCustomerRequest{CustomerId: req.GetCustomerId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.GetCustomerResponse{Customer: r.GetCustomer()}, nil
}

// GetKycStatus implements staffv1.StaffServiceServer.
func (s *Server) GetKycStatus(ctx context.Context, req *staffv1.GetKycStatusRequest) (*staffv1.GetKycStatusResponse, error) {
	if err := required("customer_id", req.GetCustomerId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*customersv1.GetKycStatusResponse, error) {
		return s.b.Customers.GetKycStatus(c, &customersv1.GetKycStatusRequest{CustomerId: req.GetCustomerId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.GetKycStatusResponse{State: r.GetState(), Latest: r.GetLatest(), CustomerStatus: r.GetCustomerStatus(), Accounts: r.GetAccounts()}, nil
}

// GetCustomerLimits implements staffv1.StaffServiceServer.
func (s *Server) GetCustomerLimits(ctx context.Context, req *staffv1.GetCustomerLimitsRequest) (*staffv1.GetCustomerLimitsResponse, error) {
	if err := required("customer_id", req.GetCustomerId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*customersv1.GetCustomerLimitsResponse, error) {
		return s.b.Customers.GetCustomerLimits(c, &customersv1.GetCustomerLimitsRequest{CustomerId: req.GetCustomerId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.GetCustomerLimitsResponse{Tier: r.GetTier(), Limits: r.GetLimits()}, nil
}

// ListScreeningCases implements staffv1.StaffServiceServer.
func (s *Server) ListScreeningCases(ctx context.Context, req *staffv1.ListScreeningCasesRequest) (*staffv1.ListScreeningCasesResponse, error) {
	r, err := call(ctx, s, func(c context.Context) (*customersv1.ListScreeningCasesResponse, error) {
		return s.b.Customers.ListScreeningCases(c, &customersv1.ListScreeningCasesRequest{
			State: req.GetState(), CustomerId: req.GetCustomerId(), PageSize: req.GetPageSize(),
		})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ListScreeningCasesResponse{Cases: r.GetCases()}, nil
}

// ResolveScreeningMatch implements staffv1.StaffServiceServer.
func (s *Server) ResolveScreeningMatch(ctx context.Context, req *staffv1.ResolveScreeningMatchRequest) (*staffv1.ResolveScreeningMatchResponse, error) {
	if err := required("case_id", req.GetCaseId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*customersv1.ResolveScreeningMatchResponse, error) {
		return s.b.Customers.ResolveScreeningMatch(c, &customersv1.ResolveScreeningMatchRequest{CaseId: req.GetCaseId(), Decision: req.GetDecision()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ResolveScreeningMatchResponse{ScreeningCase: r.GetScreeningCase()}, nil
}

// ApproveScreeningDismissal implements staffv1.StaffServiceServer.
func (s *Server) ApproveScreeningDismissal(ctx context.Context, req *staffv1.ApproveScreeningDismissalRequest) (*staffv1.ApproveScreeningDismissalResponse, error) {
	if err := required("case_id", req.GetCaseId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*customersv1.ApproveScreeningDismissalResponse, error) {
		return s.b.Customers.ApproveScreeningDismissal(c, &customersv1.ApproveScreeningDismissalRequest{CaseId: req.GetCaseId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ApproveScreeningDismissalResponse{ScreeningCase: r.GetScreeningCase()}, nil
}

// RequestCustomerChange implements staffv1.StaffServiceServer. Beyond the
// RPC's row in the role table, the kind of change decides who may make it
// (MakerRoles).
func (s *Server) RequestCustomerChange(ctx context.Context, req *staffv1.RequestCustomerChangeRequest) (*staffv1.RequestCustomerChangeResponse, error) {
	if err := required("customer_id", req.GetCustomerId()); err != nil {
		return nil, err
	}
	out := &customersv1.RequestCustomerChangeRequest{
		IdempotencyKey: req.GetIdempotencyKey(), CustomerId: req.GetCustomerId(), ReasonCode: req.GetReasonCode(),
	}
	var kind customersv1.ChangeKind
	switch ch := req.GetChange().(type) {
	case *staffv1.RequestCustomerChangeRequest_LimitOverride:
		kind, out.Change = customersv1.ChangeKind_CHANGE_KIND_LIMIT_OVERRIDE, &customersv1.RequestCustomerChangeRequest_LimitOverride{LimitOverride: ch.LimitOverride}
	case *staffv1.RequestCustomerChangeRequest_TierChange:
		kind, out.Change = customersv1.ChangeKind_CHANGE_KIND_TIER_CHANGE, &customersv1.RequestCustomerChangeRequest_TierChange{TierChange: ch.TierChange}
	case *staffv1.RequestCustomerChangeRequest_FreezeLift:
		kind, out.Change = customersv1.ChangeKind_CHANGE_KIND_FREEZE_LIFT, &customersv1.RequestCustomerChangeRequest_FreezeLift{FreezeLift: ch.FreezeLift}
	case *staffv1.RequestCustomerChangeRequest_EddClear:
		kind, out.Change = customersv1.ChangeKind_CHANGE_KIND_EDD_CLEAR, &customersv1.RequestCustomerChangeRequest_EddClear{EddClear: ch.EddClear}
	case *staffv1.RequestCustomerChangeRequest_ContactChange:
		kind, out.Change = customersv1.ChangeKind_CHANGE_KIND_CONTACT_CHANGE, &customersv1.RequestCustomerChangeRequest_ContactChange{ContactChange: ch.ContactChange}
	default:
		return nil, status.Error(codes.InvalidArgument, "change is required (exactly one kind)")
	}
	p, _ := PrincipalFrom(ctx)
	allowed := false
	for _, r := range s.makers[kind] {
		if slices.Contains(p.Roles, r) {
			allowed = true
		}
	}
	if !allowed {
		noteRefusal(ctx, "no role may make a change of kind "+kind.String())
		return nil, errForbidden
	}
	r, err := call(ctx, s, func(c context.Context) (*customersv1.RequestCustomerChangeResponse, error) {
		return s.b.Customers.RequestCustomerChange(c, out)
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.RequestCustomerChangeResponse{Change: r.GetChange(), Replayed: r.GetReplayed()}, nil
}

// ApproveCustomerChange implements staffv1.StaffServiceServer.
func (s *Server) ApproveCustomerChange(ctx context.Context, req *staffv1.ApproveCustomerChangeRequest) (*staffv1.ApproveCustomerChangeResponse, error) {
	if err := required("change_id", req.GetChangeId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*customersv1.ApproveCustomerChangeResponse, error) {
		return s.b.Customers.ApproveCustomerChange(c, &customersv1.ApproveCustomerChangeRequest{ChangeId: req.GetChangeId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ApproveCustomerChangeResponse{Change: r.GetChange()}, nil
}

// RejectCustomerChange implements staffv1.StaffServiceServer.
func (s *Server) RejectCustomerChange(ctx context.Context, req *staffv1.RejectCustomerChangeRequest) (*staffv1.RejectCustomerChangeResponse, error) {
	if err := required("change_id", req.GetChangeId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*customersv1.RejectCustomerChangeResponse, error) {
		return s.b.Customers.RejectCustomerChange(c, &customersv1.RejectCustomerChangeRequest{ChangeId: req.GetChangeId(), ReasonCode: req.GetReasonCode()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.RejectCustomerChangeResponse{Change: r.GetChange()}, nil
}

// ListCustomerChanges implements staffv1.StaffServiceServer.
func (s *Server) ListCustomerChanges(ctx context.Context, req *staffv1.ListCustomerChangesRequest) (*staffv1.ListCustomerChangesResponse, error) {
	r, err := call(ctx, s, func(c context.Context) (*customersv1.ListCustomerChangesResponse, error) {
		return s.b.Customers.ListCustomerChanges(c, &customersv1.ListCustomerChangesRequest{
			CustomerId: req.GetCustomerId(), State: req.GetState(), PageSize: req.GetPageSize(),
		})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ListCustomerChangesResponse{Changes: r.GetChanges()}, nil
}

// GetPayment implements staffv1.StaffServiceServer.
func (s *Server) GetPayment(ctx context.Context, req *staffv1.GetPaymentRequest) (*staffv1.GetPaymentResponse, error) {
	if err := required("payment_id", req.GetPaymentId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*paymentsv1.GetPaymentResponse, error) {
		return s.b.Payments.GetPayment(c, &paymentsv1.GetPaymentRequest{PaymentId: req.GetPaymentId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.GetPaymentResponse{Payment: r.GetPayment()}, nil
}

// ListPayments implements staffv1.StaffServiceServer.
func (s *Server) ListPayments(ctx context.Context, req *staffv1.ListPaymentsRequest) (*staffv1.ListPaymentsResponse, error) {
	if err := required("customer_id", req.GetCustomerId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*paymentsv1.ListPaymentsResponse, error) {
		return s.b.Payments.ListPayments(c, &paymentsv1.ListPaymentsRequest{
			CustomerId: req.GetCustomerId(), PageSize: req.GetPageSize(), PageToken: req.GetPageToken(),
		})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ListPaymentsResponse{Payments: r.GetPayments(), NextPageToken: r.GetNextPageToken()}, nil
}

// GetAccount implements staffv1.StaffServiceServer.
func (s *Server) GetAccount(ctx context.Context, req *staffv1.GetAccountRequest) (*staffv1.GetAccountResponse, error) {
	if err := required("account_id", req.GetAccountId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*ledgerv1.Account, error) {
		return s.b.Ledger.GetAccount(c, &ledgerv1.GetAccountRequest{AccountId: req.GetAccountId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.GetAccountResponse{Account: r}, nil
}

// ListEntries implements staffv1.StaffServiceServer.
func (s *Server) ListEntries(ctx context.Context, req *staffv1.ListEntriesRequest) (*staffv1.ListEntriesResponse, error) {
	if err := required("account_id", req.GetAccountId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*ledgerv1.ListEntriesResponse, error) {
		return s.b.Ledger.ListEntries(c, &ledgerv1.ListEntriesRequest{
			AccountId: req.GetAccountId(), PageSize: req.GetPageSize(), PageToken: req.GetPageToken(),
		})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ListEntriesResponse{Items: r.GetItems(), NextPageToken: r.GetNextPageToken()}, nil
}
