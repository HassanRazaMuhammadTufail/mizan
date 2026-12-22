package staffapi

import (
	"context"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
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
	Aml       amlv1.AmlServiceClient
}

// Server implements staffv1.StaffServiceServer. Every handler runs after
// Guard.Unary has verified the person and their role, and calls one backend
// as the staff API with x-mizan-actor: user:<sub>.
type Server struct {
	staffv1.UnimplementedStaffServiceServer
	b          Backends
	makers     map[customersv1.ChangeKind][]string
	strReaders []string
	timeout    time.Duration
}

// NewServer returns the staff API over b.
func NewServer(b Backends) *Server {
	return &Server{b: b, makers: MakerRoles(), strReaders: StrReaders(), timeout: DefaultBackendTimeout}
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
	Extra       []grpc.ServerOption // e.g. tracing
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
	gs := grpc.NewServer(append([]grpc.ServerOption{
		grpc.Creds(creds),
		grpc.MaxRecvMsgSize(maxRequestBytes),
		grpc.ChainUnaryInterceptor(reasonInMessage, o.Guard.Unary()),
		grpc.ChainStreamInterceptor(o.Guard.Stream()),
	}, o.Extra...)...)
	staffv1.RegisterStaffServiceServer(gs, s)
	return gs
}

// reasonPattern is what an ErrorInfo reason must look like to be copied into
// the status message: an upper-case code, never free text.
var reasonPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// reasonInMessage makes every error that carries a google.rpc.ErrorInfo also
// carry its reason at the start of the status message, as
// "<REASON>: <message>" (just "<REASON>" if the message is empty), unless the
// message already starts that way. Kong's grpc-web plugin drops
// grpc-status-details-bin, so this is how the console gets the reason
// (docs/design/staff-api.md, "Errors"). The details are kept for gRPC
// callers. The reason is a code; the message is the one that was going out
// anyway, so nothing new reaches the browser.
func reasonInMessage(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	resp, err := handler(ctx, req)
	if err == nil {
		return resp, nil
	}
	return resp, withReasonInMessage(err)
}

func withReasonInMessage(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	reason := ""
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			reason = info.GetReason()
			break
		}
	}
	if !reasonPattern.MatchString(reason) {
		return err
	}
	msg := st.Message()
	if msg == reason || strings.HasPrefix(msg, reason+": ") {
		return err
	}
	if msg == "" {
		msg = reason
	} else {
		msg = reason + ": " + msg
	}
	p := st.Proto()
	p.Message = msg
	return status.FromProto(p).Err()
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

// ListAlerts implements staffv1.StaffServiceServer.
func (s *Server) ListAlerts(ctx context.Context, req *staffv1.ListAlertsRequest) (*staffv1.ListAlertsResponse, error) {
	r, err := call(ctx, s, func(c context.Context) (*amlv1.ListAlertsResponse, error) {
		return s.b.Aml.ListAlerts(c, &amlv1.ListAlertsRequest{
			Statuses: req.GetStatuses(), Rule: req.GetRule(), CustomerId: req.GetCustomerId(), AssignedTo: req.GetAssignedTo(),
			PageSize: req.GetPageSize(), PageToken: req.GetPageToken(),
		})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ListAlertsResponse{Alerts: r.GetAlerts(), NextPageToken: r.GetNextPageToken()}, nil
}

// GetAlert implements staffv1.StaffServiceServer.
func (s *Server) GetAlert(ctx context.Context, req *staffv1.GetAlertRequest) (*staffv1.GetAlertResponse, error) {
	if err := required("alert_id", req.GetAlertId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.GetAlertResponse, error) {
		return s.b.Aml.GetAlert(c, &amlv1.GetAlertRequest{AlertId: req.GetAlertId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.GetAlertResponse{Alert: r.GetAlert(), History: r.GetHistory()}, nil
}

// GetTriageDraft implements staffv1.StaffServiceServer: the triage agent's
// newest draft for an alert, as the AML service returns it.
func (s *Server) GetTriageDraft(ctx context.Context, req *staffv1.GetTriageDraftRequest) (*staffv1.GetTriageDraftResponse, error) {
	if err := required("alert_id", req.GetAlertId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.GetTriageDraftResponse, error) {
		return s.b.Aml.GetTriageDraft(c, &amlv1.GetTriageDraftRequest{AlertId: req.GetAlertId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.GetTriageDraftResponse{Draft: r.GetDraft(), AlertVersion: r.GetAlertVersion(), Stale: r.GetStale()}, nil
}

// AssignAlert implements staffv1.StaffServiceServer.
func (s *Server) AssignAlert(ctx context.Context, req *staffv1.AssignAlertRequest) (*staffv1.AssignAlertResponse, error) {
	if err := required("alert_id", req.GetAlertId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.AssignAlertResponse, error) {
		return s.b.Aml.AssignAlert(c, &amlv1.AssignAlertRequest{AlertId: req.GetAlertId(), Assignee: req.GetAssignee()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.AssignAlertResponse{Alert: r.GetAlert()}, nil
}

// CloseAlert implements staffv1.StaffServiceServer.
func (s *Server) CloseAlert(ctx context.Context, req *staffv1.CloseAlertRequest) (*staffv1.CloseAlertResponse, error) {
	if err := required("alert_id", req.GetAlertId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.CloseAlertResponse, error) {
		return s.b.Aml.CloseAlert(c, &amlv1.CloseAlertRequest{AlertId: req.GetAlertId(), Reason: req.GetReason()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.CloseAlertResponse{Alert: r.GetAlert()}, nil
}

// EscalateAlert implements staffv1.StaffServiceServer.
func (s *Server) EscalateAlert(ctx context.Context, req *staffv1.EscalateAlertRequest) (*staffv1.EscalateAlertResponse, error) {
	if err := required("alert_id", req.GetAlertId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.EscalateAlertResponse, error) {
		return s.b.Aml.EscalateAlert(c, &amlv1.EscalateAlertRequest{AlertId: req.GetAlertId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.EscalateAlertResponse{Alert: r.GetAlert()}, nil
}

// DraftStr implements staffv1.StaffServiceServer. The narrative goes to the
// AML service and nowhere else: the audit line has the alert id only.
func (s *Server) DraftStr(ctx context.Context, req *staffv1.DraftStrRequest) (*staffv1.DraftStrResponse, error) {
	if err := required("alert_id", req.GetAlertId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.DraftStrResponse, error) {
		return s.b.Aml.DraftStr(c, &amlv1.DraftStrRequest{AlertId: req.GetAlertId(), Typology: req.GetTypology(), Narrative: req.GetNarrative()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.DraftStrResponse{Str: r.GetStr()}, nil
}

// readsAllStrs reports whether the caller may read every STR case, not just
// the ones they drafted.
func (s *Server) readsAllStrs(ctx context.Context) (Principal, bool) {
	p, _ := PrincipalFrom(ctx)
	for _, r := range s.strReaders {
		if slices.Contains(p.Roles, r) {
			return p, true
		}
	}
	return p, false
}

// errStrNotFound is what a person who may not read an STR gets: the same
// status as for an STR that does not exist, so it is no oracle.
func errStrNotFound() error {
	st := status.New(codes.NotFound, "no such STR")
	if withInfo, err := st.WithDetails(&errdetails.ErrorInfo{
		Domain: "aml.mizan", Reason: strings.TrimPrefix(amlv1.ErrorReason_ERROR_REASON_STR_NOT_FOUND.String(), "ERROR_REASON_"),
	}); err == nil {
		st = withInfo
	}
	return st.Err()
}

// GetStr implements staffv1.StaffServiceServer. Beyond the role table, a
// person who is not an STR reader sees only cases they drafted.
func (s *Server) GetStr(ctx context.Context, req *staffv1.GetStrRequest) (*staffv1.GetStrResponse, error) {
	if err := required("str_id", req.GetStrId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.GetStrResponse, error) {
		return s.b.Aml.GetStr(c, &amlv1.GetStrRequest{StrId: req.GetStrId()})
	})
	if err != nil {
		return nil, err
	}
	if p, all := s.readsAllStrs(ctx); !all && r.GetStr().GetDraftedBy() != p.Actor() {
		noteRefusal(ctx, "str drafted by someone else")
		return nil, errStrNotFound()
	}
	return &staffv1.GetStrResponse{Str: r.GetStr(), Exports: r.GetExports()}, nil
}

// ListStrs implements staffv1.StaffServiceServer. A person who is not an STR
// reader gets only the cases they drafted, out of the AML service's page.
func (s *Server) ListStrs(ctx context.Context, req *staffv1.ListStrsRequest) (*staffv1.ListStrsResponse, error) {
	r, err := call(ctx, s, func(c context.Context) (*amlv1.ListStrsResponse, error) {
		return s.b.Aml.ListStrs(c, &amlv1.ListStrsRequest{AlertId: req.GetAlertId(), States: req.GetStates()})
	})
	if err != nil {
		return nil, err
	}
	strs := r.GetStrs()
	if p, all := s.readsAllStrs(ctx); !all {
		strs = slices.DeleteFunc(slices.Clone(strs), func(c *amlv1.StrCase) bool { return c.GetDraftedBy() != p.Actor() })
	}
	return &staffv1.ListStrsResponse{Strs: strs}, nil
}

// ApproveStr implements staffv1.StaffServiceServer.
func (s *Server) ApproveStr(ctx context.Context, req *staffv1.ApproveStrRequest) (*staffv1.ApproveStrResponse, error) {
	if err := required("str_id", req.GetStrId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.ApproveStrResponse, error) {
		return s.b.Aml.ApproveStr(c, &amlv1.ApproveStrRequest{StrId: req.GetStrId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ApproveStrResponse{Str: r.GetStr()}, nil
}

// RejectStr implements staffv1.StaffServiceServer.
func (s *Server) RejectStr(ctx context.Context, req *staffv1.RejectStrRequest) (*staffv1.RejectStrResponse, error) {
	if err := required("str_id", req.GetStrId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.RejectStrResponse, error) {
		return s.b.Aml.RejectStr(c, &amlv1.RejectStrRequest{StrId: req.GetStrId(), Reason: req.GetReason()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.RejectStrResponse{Str: r.GetStr()}, nil
}

// WithdrawStr implements staffv1.StaffServiceServer.
func (s *Server) WithdrawStr(ctx context.Context, req *staffv1.WithdrawStrRequest) (*staffv1.WithdrawStrResponse, error) {
	if err := required("str_id", req.GetStrId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.WithdrawStrResponse, error) {
		return s.b.Aml.WithdrawStr(c, &amlv1.WithdrawStrRequest{StrId: req.GetStrId(), Reason: req.GetReason()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.WithdrawStrResponse{Str: r.GetStr()}, nil
}

// ExportStr implements staffv1.StaffServiceServer. The XML is passed through
// to the console and not logged.
func (s *Server) ExportStr(ctx context.Context, req *staffv1.ExportStrRequest) (*staffv1.ExportStrResponse, error) {
	if err := required("str_id", req.GetStrId()); err != nil {
		return nil, err
	}
	r, err := call(ctx, s, func(c context.Context) (*amlv1.ExportStrResponse, error) {
		return s.b.Aml.ExportStr(c, &amlv1.ExportStrRequest{StrId: req.GetStrId()})
	})
	if err != nil {
		return nil, err
	}
	return &staffv1.ExportStrResponse{Str: r.GetStr(), Xml: r.GetXml(), XmlSha256: r.GetXmlSha256()}, nil
}
