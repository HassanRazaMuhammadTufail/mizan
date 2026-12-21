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

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	staffv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/staff/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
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

func bufDial(t *testing.T, lis *bufconn.Listener, creds credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// newEnv runs the staff API over mutual TLS (as Kong would reach it) in
// front of fake backends that record what they were sent.
func newEnv(t *testing.T) *env {
	t.Helper()
	rec := &recorder{}
	backend := bufServe(t, func(s *grpc.Server) {
		customersv1.RegisterCustomerServiceServer(s, fakeCustomers{r: rec})
		paymentsv1.RegisterPaymentServiceServer(s, fakePayments{r: rec})
		ledgerv1.RegisterLedgerServiceServer(s, fakeLedger{r: rec})
	})
	bc := bufDial(t, backend, insecure.NewCredentials())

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
	})
	gs := staffapi.NewGRPCServer(srv, staffapi.ServerOptions{Credentials: credentials.NewTLS(serverTLS), Guard: guard})
	lis := bufconn.Listen(1 << 20)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	e := &env{rec: rec, logs: logs, ca: ca, lis: lis}
	e.dialT = func(files mtls.Files) staffv1.StaffServiceClient {
		cfg, err := mtls.ClientConfig(files, "staffapi")
		if err != nil {
			t.Fatal(err)
		}
		return staffv1.NewStaffServiceClient(bufDial(t, lis, credentials.NewTLS(cfg)))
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
