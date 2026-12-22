package staffapi_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	staffv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/staff/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/staffapi"
)

// recorder keeps the metadata every fake backend call arrived with.
type recorder struct {
	mu    sync.Mutex
	calls []metadata.MD
	err   error // returned by every fake call when set
}

func (r *recorder) record(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, md.Copy())
	return r.err
}

func (r *recorder) snapshot() []metadata.MD {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func (r *recorder) setErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

type fakeCustomers struct {
	customersv1.UnimplementedCustomerServiceServer
	r *recorder
}

func (f fakeCustomers) GetCustomer(ctx context.Context, req *customersv1.GetCustomerRequest) (*customersv1.GetCustomerResponse, error) {
	if err := f.r.record(ctx); err != nil {
		return nil, err
	}
	return &customersv1.GetCustomerResponse{Customer: &customersv1.Customer{Id: req.GetCustomerId(), FullNameMasked: "M*** A***"}}, nil
}
func (f fakeCustomers) GetKycStatus(ctx context.Context, _ *customersv1.GetKycStatusRequest) (*customersv1.GetKycStatusResponse, error) {
	return &customersv1.GetKycStatusResponse{}, f.r.record(ctx)
}
func (f fakeCustomers) GetCustomerLimits(ctx context.Context, _ *customersv1.GetCustomerLimitsRequest) (*customersv1.GetCustomerLimitsResponse, error) {
	return &customersv1.GetCustomerLimitsResponse{}, f.r.record(ctx)
}
func (f fakeCustomers) ListScreeningCases(ctx context.Context, _ *customersv1.ListScreeningCasesRequest) (*customersv1.ListScreeningCasesResponse, error) {
	return &customersv1.ListScreeningCasesResponse{}, f.r.record(ctx)
}
func (f fakeCustomers) ResolveScreeningMatch(ctx context.Context, _ *customersv1.ResolveScreeningMatchRequest) (*customersv1.ResolveScreeningMatchResponse, error) {
	return &customersv1.ResolveScreeningMatchResponse{}, f.r.record(ctx)
}
func (f fakeCustomers) ApproveScreeningDismissal(ctx context.Context, _ *customersv1.ApproveScreeningDismissalRequest) (*customersv1.ApproveScreeningDismissalResponse, error) {
	return &customersv1.ApproveScreeningDismissalResponse{}, f.r.record(ctx)
}
func (f fakeCustomers) RequestCustomerChange(ctx context.Context, req *customersv1.RequestCustomerChangeRequest) (*customersv1.RequestCustomerChangeResponse, error) {
	if err := f.r.record(ctx); err != nil {
		return nil, err
	}
	return &customersv1.RequestCustomerChangeResponse{Change: &customersv1.CustomerChange{Id: "chg-1", CustomerId: req.GetCustomerId()}}, nil
}
func (f fakeCustomers) ApproveCustomerChange(ctx context.Context, _ *customersv1.ApproveCustomerChangeRequest) (*customersv1.ApproveCustomerChangeResponse, error) {
	return &customersv1.ApproveCustomerChangeResponse{}, f.r.record(ctx)
}
func (f fakeCustomers) RejectCustomerChange(ctx context.Context, _ *customersv1.RejectCustomerChangeRequest) (*customersv1.RejectCustomerChangeResponse, error) {
	return &customersv1.RejectCustomerChangeResponse{}, f.r.record(ctx)
}
func (f fakeCustomers) ListCustomerChanges(ctx context.Context, _ *customersv1.ListCustomerChangesRequest) (*customersv1.ListCustomerChangesResponse, error) {
	return &customersv1.ListCustomerChangesResponse{}, f.r.record(ctx)
}

type fakePayments struct {
	paymentsv1.UnimplementedPaymentServiceServer
	r *recorder
}

func (f fakePayments) GetPayment(ctx context.Context, _ *paymentsv1.GetPaymentRequest) (*paymentsv1.GetPaymentResponse, error) {
	return &paymentsv1.GetPaymentResponse{}, f.r.record(ctx)
}
func (f fakePayments) ListPayments(ctx context.Context, _ *paymentsv1.ListPaymentsRequest) (*paymentsv1.ListPaymentsResponse, error) {
	return &paymentsv1.ListPaymentsResponse{}, f.r.record(ctx)
}

type fakeLedger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	r *recorder
}

func (f fakeLedger) GetAccount(ctx context.Context, _ *ledgerv1.GetAccountRequest) (*ledgerv1.Account, error) {
	return &ledgerv1.Account{}, f.r.record(ctx)
}
func (f fakeLedger) ListEntries(ctx context.Context, _ *ledgerv1.ListEntriesRequest) (*ledgerv1.ListEntriesResponse, error) {
	return &ledgerv1.ListEntriesResponse{}, f.r.record(ctx)
}

type fakeAml struct {
	amlv1.UnimplementedAmlServiceServer
	r *recorder
}

// actorOf is the x-mizan-actor the staff API sent.
func actorOf(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("x-mizan-actor"); len(v) == 1 {
		return v[0]
	}
	return ""
}

func (f fakeAml) ListAlerts(ctx context.Context, _ *amlv1.ListAlertsRequest) (*amlv1.ListAlertsResponse, error) {
	return &amlv1.ListAlertsResponse{}, f.r.record(ctx)
}
func (f fakeAml) GetAlert(ctx context.Context, _ *amlv1.GetAlertRequest) (*amlv1.GetAlertResponse, error) {
	return &amlv1.GetAlertResponse{}, f.r.record(ctx)
}
func (f fakeAml) GetTriageDraft(ctx context.Context, req *amlv1.GetTriageDraftRequest) (*amlv1.GetTriageDraftResponse, error) {
	return &amlv1.GetTriageDraftResponse{Draft: &amlv1.TriageDraft{AlertId: req.GetAlertId(), AlertVersion: 2}, AlertVersion: 3, Stale: true}, f.r.record(ctx)
}
func (f fakeAml) AssignAlert(ctx context.Context, _ *amlv1.AssignAlertRequest) (*amlv1.AssignAlertResponse, error) {
	return &amlv1.AssignAlertResponse{}, f.r.record(ctx)
}
func (f fakeAml) CloseAlert(ctx context.Context, _ *amlv1.CloseAlertRequest) (*amlv1.CloseAlertResponse, error) {
	return &amlv1.CloseAlertResponse{}, f.r.record(ctx)
}
func (f fakeAml) EscalateAlert(ctx context.Context, _ *amlv1.EscalateAlertRequest) (*amlv1.EscalateAlertResponse, error) {
	return &amlv1.EscalateAlertResponse{}, f.r.record(ctx)
}
func (f fakeAml) DraftStr(ctx context.Context, req *amlv1.DraftStrRequest) (*amlv1.DraftStrResponse, error) {
	if err := f.r.record(ctx); err != nil {
		return nil, err
	}
	return &amlv1.DraftStrResponse{Str: &amlv1.StrCase{StrId: "str-new", AlertId: req.GetAlertId(), Narrative: req.GetNarrative(), DraftedBy: actorOf(ctx)}}, nil
}

// GetStr: "str-own" was drafted by the caller, anything else by someone else.
func (f fakeAml) GetStr(ctx context.Context, req *amlv1.GetStrRequest) (*amlv1.GetStrResponse, error) {
	if err := f.r.record(ctx); err != nil {
		return nil, err
	}
	by := "user:someone-else"
	if req.GetStrId() == "str-own" {
		by = actorOf(ctx)
	}
	return &amlv1.GetStrResponse{Str: &amlv1.StrCase{StrId: req.GetStrId(), DraftedBy: by, Narrative: "n"}}, nil
}

// ListStrs: one case drafted by the caller, two by others.
func (f fakeAml) ListStrs(ctx context.Context, _ *amlv1.ListStrsRequest) (*amlv1.ListStrsResponse, error) {
	if err := f.r.record(ctx); err != nil {
		return nil, err
	}
	return &amlv1.ListStrsResponse{Strs: []*amlv1.StrCase{
		{StrId: "str-a", DraftedBy: "user:someone-else"},
		{StrId: "str-b", DraftedBy: actorOf(ctx)},
		{StrId: "str-c", DraftedBy: "user:another"},
	}}, nil
}
func (f fakeAml) ApproveStr(ctx context.Context, _ *amlv1.ApproveStrRequest) (*amlv1.ApproveStrResponse, error) {
	return &amlv1.ApproveStrResponse{}, f.r.record(ctx)
}
func (f fakeAml) RejectStr(ctx context.Context, _ *amlv1.RejectStrRequest) (*amlv1.RejectStrResponse, error) {
	return &amlv1.RejectStrResponse{}, f.r.record(ctx)
}
func (f fakeAml) WithdrawStr(ctx context.Context, _ *amlv1.WithdrawStrRequest) (*amlv1.WithdrawStrResponse, error) {
	return &amlv1.WithdrawStrResponse{}, f.r.record(ctx)
}

// exportXML stands in for a goAML file; it must never reach the log.
const exportXML = `<report><rentity_id>FIU-TEST-ENTITY</rentity_id><reason>exported-body-marker</reason></report>`

func (f fakeAml) ExportStr(ctx context.Context, req *amlv1.ExportStrRequest) (*amlv1.ExportStrResponse, error) {
	if err := f.r.record(ctx); err != nil {
		return nil, err
	}
	return &amlv1.ExportStrResponse{Str: &amlv1.StrCase{StrId: req.GetStrId()}, Xml: []byte(exportXML), XmlSha256: "ab12"}, nil
}

// syncBuffer is a log sink safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	rec   *recorder
	logs  *syncBuffer
	ca    *mtlstest.CA
	lis   *bufconn.Listener
	kong  staffv1.StaffServiceClient // as Kong's staff identity, "console"
	dialT func(files mtls.Files) staffv1.StaffServiceClient
}

func bufServe(t *testing.T, register func(*grpc.Server), opts ...grpc.ServerOption) *bufconn.Listener {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer(opts...)
	register(s)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return lis
}

func bufDial(t *testing.T, lis *bufconn.Listener, creds credentials.TransportCredentials, opts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///bufnet", append([]grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(creds)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// newEnv runs the staff API over mutual TLS (as Kong would reach it) in
// front of fake backends that record what they were sent.
func newEnv(t *testing.T) *env { return newEnvTraced(t, nil) }

// newEnvTraced is newEnv with the staff API traced by tp as cmd/staffapi does
// it, and backends that continue the trace (a nil tp traces nothing).
func newEnvTraced(t *testing.T, tp *otel.Provider) *env {
	t.Helper()
	rec := &recorder{}
	backend := bufServe(t, func(s *grpc.Server) {
		customersv1.RegisterCustomerServiceServer(s, fakeCustomers{r: rec})
		paymentsv1.RegisterPaymentServiceServer(s, fakePayments{r: rec})
		ledgerv1.RegisterLedgerServiceServer(s, fakeLedger{r: rec})
		amlv1.RegisterAmlServiceServer(s, fakeAml{r: rec})
	}, tp.ServerOptions()...)
	bc := bufDial(t, backend, insecure.NewCredentials(), tp.DialOptions()...)

	ca := mtlstest.NewCA(t, "test-ca")
	serverTLS, err := mtls.ServerConfig(ca.Issue("staffapi"))
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	guard := &staffapi.Guard{
		Callers: []string{"console"}, Caller: staffapi.CertCaller, Verifier: verifier(t),
		Policy: staffapi.StaffPolicy(), Logger: logging.New(logs, "staffapi", nil),
	}
	srv := staffapi.NewServer(staffapi.Backends{
		Customers: customersv1.NewCustomerServiceClient(bc),
		Payments:  paymentsv1.NewPaymentServiceClient(bc),
		Ledger:    ledgerv1.NewLedgerServiceClient(bc),
		Aml:       amlv1.NewAmlServiceClient(bc),
	})
	gs := staffapi.NewGRPCServer(srv, staffapi.ServerOptions{Credentials: credentials.NewTLS(serverTLS), Guard: guard,
		Extra: tp.ServerOptions(otel.PublicEndpoint())})
	lis := bufconn.Listen(1 << 20)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	e := &env{rec: rec, logs: logs, ca: ca, lis: lis}
	e.dialT = func(files mtls.Files) staffv1.StaffServiceClient {
		cfg, err := mtls.ClientConfig(files, "staffapi")
		if err != nil {
			t.Fatal(err)
		}
		return staffv1.NewStaffServiceClient(bufDial(t, lis, credentials.NewTLS(cfg), tp.DialOptions()...))
	}
	e.kong = e.dialT(ca.Issue("console"))
	return e
}

// withToken is the context Kong would send: the bearer token, and the
// actor Kong derived from it.
func withToken(token, actor string) context.Context {
	md := metadata.Pairs("authorization", "Bearer "+token, "x-correlation-id", "4f1c7c1e-0000-4000-8000-000000000001")
	if actor != "" {
		md.Set("x-mizan-actor", actor)
	}
	return metadata.NewOutgoingContext(context.Background(), md)
}

// rpcs calls every staff RPC with a valid request.
var rpcs = map[string]func(context.Context, staffv1.StaffServiceClient) error{
	staffv1.StaffService_GetCustomer_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.GetCustomer(ctx, &staffv1.GetCustomerRequest{CustomerId: "cust-1"})
		return err
	},
	staffv1.StaffService_GetKycStatus_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.GetKycStatus(ctx, &staffv1.GetKycStatusRequest{CustomerId: "cust-1"})
		return err
	},
	staffv1.StaffService_GetCustomerLimits_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.GetCustomerLimits(ctx, &staffv1.GetCustomerLimitsRequest{CustomerId: "cust-1"})
		return err
	},
	staffv1.StaffService_ListScreeningCases_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ListScreeningCases(ctx, &staffv1.ListScreeningCasesRequest{})
		return err
	},
	staffv1.StaffService_ResolveScreeningMatch_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ResolveScreeningMatch(ctx, &staffv1.ResolveScreeningMatchRequest{CaseId: "case-1", Decision: customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM})
		return err
	},
	staffv1.StaffService_ApproveScreeningDismissal_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ApproveScreeningDismissal(ctx, &staffv1.ApproveScreeningDismissalRequest{CaseId: "case-1"})
		return err
	},
	// The coarse row allows compliance and operations; a limit override is
	// operations' alone (MakerRoles), checked separately below.
	staffv1.StaffService_RequestCustomerChange_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.RequestCustomerChange(ctx, &staffv1.RequestCustomerChangeRequest{
			IdempotencyKey: "k1", CustomerId: "cust-1", ReasonCode: "customer_request",
			Change: &staffv1.RequestCustomerChangeRequest_EddClear{EddClear: &customersv1.EddClear{}},
		})
		return err
	},
	staffv1.StaffService_ApproveCustomerChange_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ApproveCustomerChange(ctx, &staffv1.ApproveCustomerChangeRequest{ChangeId: "chg-1"})
		return err
	},
	staffv1.StaffService_RejectCustomerChange_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.RejectCustomerChange(ctx, &staffv1.RejectCustomerChangeRequest{ChangeId: "chg-1", ReasonCode: "not_justified"})
		return err
	},
	staffv1.StaffService_ListCustomerChanges_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ListCustomerChanges(ctx, &staffv1.ListCustomerChangesRequest{})
		return err
	},
	staffv1.StaffService_GetPayment_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.GetPayment(ctx, &staffv1.GetPaymentRequest{PaymentId: "pay-1"})
		return err
	},
	staffv1.StaffService_ListPayments_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ListPayments(ctx, &staffv1.ListPaymentsRequest{CustomerId: "cust-1"})
		return err
	},
	staffv1.StaffService_GetAccount_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.GetAccount(ctx, &staffv1.GetAccountRequest{AccountId: "acct-1"})
		return err
	},
	staffv1.StaffService_ListEntries_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ListEntries(ctx, &staffv1.ListEntriesRequest{AccountId: "acct-1"})
		return err
	},
	staffv1.StaffService_ListAlerts_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ListAlerts(ctx, &staffv1.ListAlertsRequest{Statuses: []amlv1.AlertStatus{amlv1.AlertStatus_ALERT_STATUS_OPEN}})
		return err
	},
	staffv1.StaffService_GetAlert_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.GetAlert(ctx, &staffv1.GetAlertRequest{AlertId: "alert-1"})
		return err
	},
	staffv1.StaffService_GetTriageDraft_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.GetTriageDraft(ctx, &staffv1.GetTriageDraftRequest{AlertId: "alert-1"})
		return err
	},
	staffv1.StaffService_AssignAlert_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.AssignAlert(ctx, &staffv1.AssignAlertRequest{AlertId: "alert-1"})
		return err
	},
	staffv1.StaffService_CloseAlert_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.CloseAlert(ctx, &staffv1.CloseAlertRequest{AlertId: "alert-1", Reason: amlv1.CloseReason_CLOSE_REASON_FALSE_POSITIVE})
		return err
	},
	staffv1.StaffService_EscalateAlert_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.EscalateAlert(ctx, &staffv1.EscalateAlertRequest{AlertId: "alert-1"})
		return err
	},
	staffv1.StaffService_DraftStr_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.DraftStr(ctx, &staffv1.DraftStrRequest{AlertId: "alert-1", Typology: "STRUCTURING", Narrative: "Cash deposits under the threshold."})
		return err
	},
	// "str-own" is the caller's own draft, so an analyst may read it.
	staffv1.StaffService_GetStr_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.GetStr(ctx, &staffv1.GetStrRequest{StrId: "str-own"})
		return err
	},
	staffv1.StaffService_ListStrs_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ListStrs(ctx, &staffv1.ListStrsRequest{})
		return err
	},
	staffv1.StaffService_ApproveStr_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ApproveStr(ctx, &staffv1.ApproveStrRequest{StrId: "str-1"})
		return err
	},
	staffv1.StaffService_RejectStr_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.RejectStr(ctx, &staffv1.RejectStrRequest{StrId: "str-1", Reason: amlv1.StrEndReason_STR_END_REASON_NOT_SUSPICIOUS})
		return err
	},
	staffv1.StaffService_WithdrawStr_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.WithdrawStr(ctx, &staffv1.WithdrawStrRequest{StrId: "str-1", Reason: amlv1.StrEndReason_STR_END_REASON_DRAFTED_IN_ERROR})
		return err
	},
	staffv1.StaffService_ExportStr_FullMethodName: func(ctx context.Context, c staffv1.StaffServiceClient) error {
		_, err := c.ExportStr(ctx, &staffv1.ExportStrRequest{StrId: "str-1"})
		return err
	},
}

// expected is the role table written out independently of StaffPolicy, so a
// change to the policy has to be made in two places on purpose. The
// RequestCustomerChange row is for an EDD clear (compliance only).
var expected = map[string][]string{
	"GetCustomer":               {"analyst", "compliance-officer", "operations", "supervisor"},
	"GetKycStatus":              {"analyst", "compliance-officer", "operations", "supervisor"},
	"GetCustomerLimits":         {"analyst", "compliance-officer", "operations", "supervisor"},
	"ListScreeningCases":        {"analyst", "compliance-officer", "supervisor"},
	"ResolveScreeningMatch":     {"compliance-officer"},
	"ApproveScreeningDismissal": {"compliance-officer", "supervisor"},
	"RequestCustomerChange":     {"compliance-officer"},
	"ApproveCustomerChange":     {"supervisor"},
	"RejectCustomerChange":      {"supervisor"},
	"ListCustomerChanges":       {"compliance-officer", "operations", "supervisor"},
	"GetPayment":                {"analyst", "compliance-officer", "operations", "supervisor"},
	"ListPayments":              {"analyst", "compliance-officer", "operations", "supervisor"},
	"GetAccount":                {"analyst", "compliance-officer", "operations", "supervisor"},
	"ListEntries":               {"analyst", "compliance-officer", "operations", "supervisor"},
	"ListAlerts":                {"analyst", "compliance-officer", "supervisor"},
	"GetAlert":                  {"analyst", "compliance-officer", "supervisor"},
	"GetTriageDraft":            {"analyst", "compliance-officer", "supervisor"},
	"AssignAlert":               {"analyst", "compliance-officer", "supervisor"},
	"CloseAlert":                {"analyst", "compliance-officer", "supervisor"},
	"EscalateAlert":             {"analyst", "compliance-officer", "supervisor"},
	"DraftStr":                  {"analyst", "compliance-officer"},
	"GetStr":                    {"analyst", "compliance-officer"},
	"ListStrs":                  {"analyst", "compliance-officer"},
	"ApproveStr":                {"compliance-officer"},
	"RejectStr":                 {"compliance-officer"},
	"WithdrawStr":               {"analyst", "compliance-officer"},
	"ExportStr":                 {"compliance-officer"},
}

func TestPolicyCoversEveryRPC(t *testing.T) {
	p := staffapi.StaffPolicy()
	desc := staffv1.StaffService_ServiceDesc
	if len(desc.Streams) != 0 {
		t.Fatal("streams are refused by the guard; add a policy path for them first")
	}
	for _, m := range desc.Methods {
		full := "/" + desc.ServiceName + "/" + m.MethodName
		if len(p[full]) == 0 {
			t.Errorf("%s has no row in StaffPolicy", full)
		}
		if _, ok := rpcs[full]; !ok {
			t.Errorf("%s has no call in the test's rpcs", full)
		}
		if _, ok := expected[m.MethodName]; !ok {
			t.Errorf("%s has no row in the test's expected table", m.MethodName)
		}
	}
	if len(p) != len(desc.Methods) {
		t.Errorf("StaffPolicy has %d rows for %d methods", len(p), len(desc.Methods))
	}
}

func TestRoleMatrix(t *testing.T) {
	e := newEnv(t)
	roles := []string{"analyst", "compliance-officer", "operations", "supervisor", "default-roles-mizan-staff"}
	for method, callFn := range rpcs {
		name := method[strings.LastIndex(method, "/")+1:]
		for _, role := range roles {
			t.Run(name+"/"+role, func(t *testing.T) {
				sub := "user-" + role
				before := len(e.rec.snapshot())
				err := callFn(withToken(mint(t, claims(sub, role)), "user:"+sub), e.kong)
				allowed := slices.Contains(expected[name], role)
				calls := e.rec.snapshot()
				if allowed {
					if err != nil {
						t.Fatalf("refused: %v", err)
					}
					if len(calls) != before+1 {
						t.Fatalf("backend calls %d -> %d, want one", before, len(calls))
					}
					md := calls[len(calls)-1]
					if got := md.Get("x-mizan-actor"); len(got) != 1 || got[0] != "user:"+sub {
						t.Fatalf("backend actor = %v", got)
					}
					if len(md.Get("authorization")) != 0 {
						t.Fatal("the token was forwarded to the backend")
					}
					if got := md.Get("x-correlation-id"); len(got) != 1 {
						t.Fatalf("correlation id = %v", got)
					}
					return
				}
				if status.Code(err) != codes.PermissionDenied {
					t.Fatalf("err = %v, want PERMISSION_DENIED", err)
				}
				if len(calls) != before {
					t.Fatal("a refused call reached the backend")
				}
			})
		}
	}
}

func TestMakerRolesByKind(t *testing.T) {
	e := newEnv(t)
	change := func(role string, ch any) error {
		req := &staffv1.RequestCustomerChangeRequest{IdempotencyKey: "k-" + role, CustomerId: "cust-1", ReasonCode: "r"}
		switch c := ch.(type) {
		case *staffv1.RequestCustomerChangeRequest_LimitOverride:
			req.Change = c
		case *staffv1.RequestCustomerChangeRequest_FreezeLift:
			req.Change = c
		case nil:
		}
		_, err := e.kong.RequestCustomerChange(withToken(mint(t, claims("u-"+role, role)), ""), req)
		return err
	}
	limit := &staffv1.RequestCustomerChangeRequest_LimitOverride{LimitOverride: &customersv1.LimitOverride{}}
	lift := &staffv1.RequestCustomerChangeRequest_FreezeLift{FreezeLift: &customersv1.FreezeLift{}}
	if err := change("operations", limit); err != nil {
		t.Fatalf("operations limit override: %v", err)
	}
	if err := change("compliance-officer", limit); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("compliance limit override: %v", err)
	}
	if err := change("compliance-officer", lift); err != nil {
		t.Fatalf("compliance freeze lift: %v", err)
	}
	if err := change("operations", lift); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("operations freeze lift: %v", err)
	}
	if err := change("operations", nil); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no change: %v", err)
	}
	if !strings.Contains(e.logs.String(), "no role may make a change of kind CHANGE_KIND_LIMIT_OVERRIDE") {
		t.Fatal("the maker refusal is not in the audit log")
	}
}

func TestRefusedTokensAndSpoofing(t *testing.T) {
	e := newEnv(t)
	p := claims("u1", "supervisor")
	p["iat"], p["exp"] = testNow.Unix()-400, testNow.Unix()-100
	expired := mint(t, p)
	_, rogue := keys(t)
	forged := sign(rogue, map[string]any{"alg": "RS256"}, claims("u1", "supervisor"))
	p = claims("u1", "supervisor")
	p["aud"] = "account"
	wrongAud := mint(t, p)
	p = claims("u1", "supervisor")
	p["exp"] = testNow.Unix() + 3600
	longLived := mint(t, p)

	get := func(ctx context.Context) error {
		_, err := e.kong.GetCustomer(ctx, &staffv1.GetCustomerRequest{CustomerId: "cust-1"})
		return err
	}
	cases := map[string]context.Context{
		"no token at all": metadata.NewOutgoingContext(context.Background(), metadata.Pairs()),
		"x-mizan-actor without a token": metadata.NewOutgoingContext(context.Background(),
			metadata.Pairs("x-mizan-actor", "user:0198b000-0000-7000-8000-000000000004")),
		"x-mizan-actor naming someone else": withToken(mint(t, claims("u1", "analyst")), "user:supervisor-id"),
		"two actors": metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
			"authorization", "Bearer "+mint(t, claims("u1", "analyst")), "x-mizan-actor", "user:u1", "x-mizan-actor", "user:u2")),
		"expired":        withToken(expired, ""),
		"forged":         withToken(forged, ""),
		"wrong audience": withToken(wrongAud, ""),
		"long-lived":     withToken(longLived, ""),
		"basic scheme":   metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Basic dTE6cHc=")),
		"two tokens": metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
			"authorization", "Bearer "+mint(t, claims("u1", "analyst")), "authorization", "Bearer "+mint(t, claims("u2", "supervisor")))),
	}
	for name, ctx := range cases {
		t.Run(name, func(t *testing.T) {
			before := len(e.rec.snapshot())
			if err := get(ctx); status.Code(err) != codes.Unauthenticated {
				t.Fatalf("err = %v, want UNAUTHENTICATED", err)
			}
			if len(e.rec.snapshot()) != before {
				t.Fatal("a refused call reached the backend")
			}
		})
	}
	// A matching actor (what Kong sends) is fine; so is none.
	if err := get(withToken(mint(t, claims("u1", "analyst")), "user:u1")); err != nil {
		t.Fatal(err)
	}
	if err := get(withToken(mint(t, claims("u1", "analyst")), "")); err != nil {
		t.Fatal(err)
	}
	logs := e.logs.String()
	for _, want := range []string{`"refusal":"x-mizan-actor does not match the token"`, `"refusal":"token: expired"`,
		`"refusal":"token: signature"`, `"refusal":"token: audience"`, `"refusal":"token: lifetime"`,
		`"refusal":"authorization header missing or repeated"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("audit log lacks %s", want)
		}
	}
}

func TestOnlyKongsIdentityMayCall(t *testing.T) {
	e := newEnv(t)
	tok := mint(t, claims("u1", "supervisor"))
	// A service with a valid certificate from the CA, a valid token, but not
	// Kong's staff identity (for example a compromised payments service).
	intruder := e.dialT(e.ca.Issue("payments"))
	if _, err := intruder.GetCustomer(withToken(tok, ""), &staffv1.GetCustomerRequest{CustomerId: "c"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("payments caller: %v", err)
	}
	// No client certificate: the TLS handshake fails.
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true} //nolint:gosec // the test is that the server refuses
	anon := staffv1.NewStaffServiceClient(bufDial(t, e.lis, credentials.NewTLS(cfg)))
	if _, err := anon.GetCustomer(withToken(tok, ""), &staffv1.GetCustomerRequest{CustomerId: "c"}); err == nil {
		t.Fatal("a caller without a client certificate got through")
	}
	if n := len(e.rec.snapshot()); n != 0 {
		t.Fatalf("backend called %d times", n)
	}
}

func TestBackendErrors(t *testing.T) {
	e := newEnv(t)
	ctx := withToken(mint(t, claims("u1", "supervisor")), "")
	st, err := status.New(codes.PermissionDenied, "the approver made the request").WithDetails(&errdetails.ErrorInfo{
		Domain: "customers.mizan", Reason: "SAME_MAKER_AND_CHECKER",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.rec.setErr(st.Err())
	_, err = e.kong.ApproveCustomerChange(ctx, &staffv1.ApproveCustomerChangeRequest{ChangeId: "chg-1"})
	got := status.Convert(err)
	if got.Code() != codes.PermissionDenied || len(got.Details()) != 1 {
		t.Fatalf("passed on as %v %v", got.Code(), got.Details())
	}
	if info, ok := got.Details()[0].(*errdetails.ErrorInfo); !ok || info.GetReason() != "SAME_MAKER_AND_CHECKER" {
		t.Fatalf("details = %v", got.Details())
	}
	// Kong's grpc-web plugin drops the details, so the reason also leads
	// the status message (docs/design/staff-api.md, "Errors").
	if m := got.Message(); m != "SAME_MAKER_AND_CHECKER: the approver made the request" {
		t.Fatalf("message = %q", m)
	}
	// A message that already leads with the reason is not prefixed twice.
	st, err = status.New(codes.FailedPrecondition, "CHANGE_REQUEST_EXPIRED: too late").WithDetails(&errdetails.ErrorInfo{
		Domain: "customers.mizan", Reason: "CHANGE_REQUEST_EXPIRED",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.rec.setErr(st.Err())
	_, err = e.kong.ApproveCustomerChange(ctx, &staffv1.ApproveCustomerChangeRequest{ChangeId: "chg-1"})
	if m := status.Convert(err).Message(); m != "CHANGE_REQUEST_EXPIRED: too late" {
		t.Fatalf("message = %q", m)
	}
	// No ErrorInfo: the message is left alone.
	e.rec.setErr(status.Error(codes.FailedPrecondition, "not now"))
	_, err = e.kong.ApproveCustomerChange(ctx, &staffv1.ApproveCustomerChangeRequest{ChangeId: "chg-1"})
	if m := status.Convert(err).Message(); m != "not now" {
		t.Fatalf("message = %q", m)
	}
	// A reason that is not a plain code is not copied into the message.
	st, err = status.New(codes.FailedPrecondition, "odd").WithDetails(&errdetails.ErrorInfo{Domain: "x", Reason: "<b>no</b>"})
	if err != nil {
		t.Fatal(err)
	}
	e.rec.setErr(st.Err())
	_, err = e.kong.ApproveCustomerChange(ctx, &staffv1.ApproveCustomerChangeRequest{ChangeId: "chg-1"})
	if m := status.Convert(err).Message(); m != "odd" {
		t.Fatalf("message = %q", m)
	}

	e.rec.setErr(status.Error(codes.Unauthenticated, "actor is missing or malformed"))
	if _, err := e.kong.GetCustomer(ctx, &staffv1.GetCustomerRequest{CustomerId: "c"}); status.Code(err) != codes.Internal {
		t.Fatalf("backend UNAUTHENTICATED became %v", err)
	}
	e.rec.setErr(status.Error(codes.Unavailable, "dial tcp 10.0.0.7:9090: connection refused"))
	_, err = e.kong.GetCustomer(ctx, &staffv1.GetCustomerRequest{CustomerId: "c"})
	if status.Code(err) != codes.Unavailable || strings.Contains(err.Error(), "10.0.0.7") {
		t.Fatalf("backend UNAVAILABLE became %v", err)
	}
	e.rec.setErr(nil)
	if _, err := e.kong.GetCustomer(ctx, &staffv1.GetCustomerRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty id: %v", err)
	}
}

func TestAuditLineHasNoPII(t *testing.T) {
	e := newEnv(t)
	tok := mint(t, claims("0198b000-0000-7000-8000-000000000003", "operations"))
	const (
		mobile = "+971501234567"
		email  = "mariam.ahmed@example.ae"
	)
	_, err := e.kong.RequestCustomerChange(withToken(tok, ""), &staffv1.RequestCustomerChangeRequest{
		IdempotencyKey: "k-contact", CustomerId: "0198c000-0000-7000-8000-0000000000aa", ReasonCode: "customer_request",
		Change: &staffv1.RequestCustomerChangeRequest_ContactChange{ContactChange: &customersv1.ContactChange{Mobile: mobile, Email: email}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.kong.GetCustomer(withToken(tok, ""), &staffv1.GetCustomerRequest{CustomerId: "0198c000-0000-7000-8000-0000000000aa"}); err != nil {
		t.Fatal(err)
	}
	logs := e.logs.String()
	for _, secret := range []string{mobile, email, "M*** A***", tok, strings.Split(tok, ".")[2]} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log contains %q:\n%s", secret, logs)
		}
	}
	for _, want := range []string{
		`"msg":"staff call"`, `"actor":"user:0198b000-0000-7000-8000-000000000003"`,
		`"rpc":"/mizan.staff.v1.StaffService/RequestCustomerChange"`, `"granted_by":["operations"]`,
		`"target":{"customer_id":"0198c000-0000-7000-8000-0000000000aa"}`, `"code":"OK"`,
		`"correlation_id":"4f1c7c1e-0000-4000-8000-000000000001"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("audit log lacks %s:\n%s", want, logs)
		}
	}
	if n := strings.Count(logs, `"msg":"staff call"`); n != 2 {
		t.Fatalf("%d audit lines for 2 calls", n)
	}
}

func TestStrReadsAreOwnUnlessCompliance(t *testing.T) {
	e := newEnv(t)
	ids := func(role string) []string {
		res, err := e.kong.ListStrs(withToken(mint(t, claims("u-"+role, role)), ""), &staffv1.ListStrsRequest{})
		if err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		var out []string
		for _, c := range res.GetStrs() {
			out = append(out, c.GetStrId())
		}
		return out
	}
	if got := ids("analyst"); !slices.Equal(got, []string{"str-b"}) {
		t.Fatalf("analyst sees %v, want only their own draft", got)
	}
	if got := ids("compliance-officer"); !slices.Equal(got, []string{"str-a", "str-b", "str-c"}) {
		t.Fatalf("compliance sees %v, want all", got)
	}

	analyst := withToken(mint(t, claims("u-analyst", "analyst")), "")
	if _, err := e.kong.GetStr(analyst, &staffv1.GetStrRequest{StrId: "str-own"}); err != nil {
		t.Fatalf("analyst reading their own draft: %v", err)
	}
	// Someone else's STR looks exactly like one that does not exist.
	_, err := e.kong.GetStr(analyst, &staffv1.GetStrRequest{StrId: "str-other"})
	st := status.Convert(err)
	if st.Code() != codes.NotFound || len(st.Details()) != 1 {
		t.Fatalf("analyst reading another's STR: %v %v", st.Code(), st.Details())
	}
	if info, ok := st.Details()[0].(*errdetails.ErrorInfo); !ok || info.GetReason() != "STR_NOT_FOUND" || info.GetDomain() != "aml.mizan" {
		t.Fatalf("details = %v", st.Details())
	}
	if m := st.Message(); m != "STR_NOT_FOUND: no such STR" {
		t.Fatalf("message = %q", m)
	}
	if _, err := e.kong.GetStr(withToken(mint(t, claims("u-co", "compliance-officer")), ""), &staffv1.GetStrRequest{StrId: "str-other"}); err != nil {
		t.Fatalf("compliance reading any STR: %v", err)
	}
	if !strings.Contains(e.logs.String(), `"refusal":"str drafted by someone else"`) {
		t.Fatal("the hidden read is not in the audit log")
	}
}

func TestStrAuditHasNoNarrativeOrReport(t *testing.T) {
	e := newEnv(t)
	const narrative = "Mariam Ahmed deposited 9,900 AED nine times; see attached."
	analyst := withToken(mint(t, claims("0198b000-0000-7000-8000-000000000001", "analyst")), "")
	res, err := e.kong.DraftStr(analyst, &staffv1.DraftStrRequest{AlertId: "alert-77", Typology: "STRUCTURING", Narrative: narrative})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStr().GetNarrative() != narrative {
		t.Fatal("the narrative was not passed to the AML service unchanged")
	}
	co := withToken(mint(t, claims("0198b000-0000-7000-8000-000000000002", "compliance-officer")), "")
	exp, err := e.kong.ExportStr(co, &staffv1.ExportStrRequest{StrId: "str-9"})
	if err != nil {
		t.Fatal(err)
	}
	if string(exp.GetXml()) != exportXML || exp.GetXmlSha256() != "ab12" {
		t.Fatal("the export was not passed through unchanged")
	}
	logs := e.logs.String()
	for _, secret := range []string{"Mariam", "9,900", "exported-body-marker", "FIU-TEST-ENTITY", "STRUCTURING"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log contains %q:\n%s", secret, logs)
		}
	}
	for _, want := range []string{`"target":{"alert_id":"alert-77"}`, `"target":{"str_id":"str-9"}`, `"granted_by":["compliance-officer"]`} {
		if !strings.Contains(logs, want) {
			t.Errorf("audit log lacks %s:\n%s", want, logs)
		}
	}
}

func TestStrSeparationOfDutiesIsPassedOn(t *testing.T) {
	e := newEnv(t)
	st, err := status.New(codes.PermissionDenied, "the drafter may not decide the STR").WithDetails(&errdetails.ErrorInfo{
		Domain: "aml.mizan", Reason: "SEPARATION_OF_DUTIES",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.rec.setErr(st.Err())
	_, err = e.kong.ApproveStr(withToken(mint(t, claims("u1", "compliance-officer")), ""), &staffv1.ApproveStrRequest{StrId: "str-1"})
	got := status.Convert(err)
	if got.Code() != codes.PermissionDenied || len(got.Details()) != 1 {
		t.Fatalf("passed on as %v %v", got.Code(), got.Details())
	}
	if info, ok := got.Details()[0].(*errdetails.ErrorInfo); !ok || info.GetReason() != "SEPARATION_OF_DUTIES" {
		t.Fatalf("details = %v", got.Details())
	}
	e.rec.setErr(nil)
	for name, f := range map[string]func() error{
		"GetAlert": func() error {
			_, err := e.kong.GetAlert(withToken(mint(t, claims("u1", "analyst")), ""), &staffv1.GetAlertRequest{})
			return err
		},
		"ExportStr": func() error {
			_, err := e.kong.ExportStr(withToken(mint(t, claims("u1", "compliance-officer")), ""), &staffv1.ExportStrRequest{})
			return err
		},
	} {
		if err := f(); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s with no id: %v", name, err)
		}
	}
}

// The triage draft reaches the console as the AML service returned it, the
// stale flag included, and "no draft yet" keeps the AML service's reason, so
// the console can tell it from a failure.
func TestTriageDraftIsPassedOn(t *testing.T) {
	e := newEnv(t)
	ctx := withToken(mint(t, claims("u1", "analyst")), "")
	r, err := e.kong.GetTriageDraft(ctx, &staffv1.GetTriageDraftRequest{AlertId: "alert-5"})
	if err != nil {
		t.Fatal(err)
	}
	if r.GetDraft().GetAlertId() != "alert-5" || r.GetDraft().GetAlertVersion() != 2 || r.GetAlertVersion() != 3 || !r.GetStale() {
		t.Fatalf("response %v", r)
	}
	st, err := status.New(codes.NotFound, "the alert has no triage draft yet").WithDetails(&errdetails.ErrorInfo{
		Domain: "aml.mizan", Reason: "TRIAGE_DRAFT_NOT_FOUND",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.rec.setErr(st.Err())
	_, err = e.kong.GetTriageDraft(ctx, &staffv1.GetTriageDraftRequest{AlertId: "alert-5"})
	got := status.Convert(err)
	if got.Code() != codes.NotFound || len(got.Details()) == 0 {
		t.Fatalf("got %v %v", got.Code(), got.Details())
	}
	if info, ok := got.Details()[0].(*errdetails.ErrorInfo); !ok || info.GetReason() != "TRIAGE_DRAFT_NOT_FOUND" {
		t.Fatalf("details = %v", got.Details())
	}
	// Operations staff have no AML role.
	e.rec.setErr(nil)
	_, err = e.kong.GetTriageDraft(withToken(mint(t, claims("u2", "operations")), ""), &staffv1.GetTriageDraftRequest{AlertId: "alert-5"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("operations: %v", err)
	}
}
