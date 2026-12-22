// Package mtlsmatrix proves, end to end, that the ledger, customers and
// payments gRPC servers enforce mutual TLS and their per-RPC allow-lists:
// every server, every caller identity scripts/certs.sh can issue (plus one
// it cannot), every RPC in the service descriptor. The matrix is generated
// from each service's policy table, so an RPC without a row fails here.
package mtlsmatrix_test

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	customers "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	ledger "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	payments "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
)

// intruder is a service name scripts/certs.sh never issues but a CA-signed
// certificate could carry.
const intruder = "intruder"

// target is one gRPC server under test.
type target struct {
	name    string // also the server certificate's CN and the name clients dial
	service string // full protobuf service name
	policy  map[string][]string
	allows  func(method, svc string) bool
	reason  func(error) string
	start   func(creds credentials.TransportCredentials) stopper
}

type stopper interface {
	Serve(net.Listener) error
	Stop(context.Context)
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func targets() []target {
	return []target{
		{
			name: "ledger", service: ledgerv1.LedgerService_ServiceDesc.ServiceName,
			policy: ledger.LedgerPolicy(), allows: ledger.LedgerPolicy().Allows, reason: ledgererr.Reason,
			start: func(c credentials.TransportCredentials) stopper {
				return ledger.NewGRPCServer(ledgerv1.UnimplementedLedgerServiceServer{},
					ledger.ServerOptions{Credentials: c, Policy: ledger.LedgerPolicy(), Caller: ledger.CertService, Logger: quiet()})
			},
		},
		{
			name: "customers", service: customersv1.CustomerService_ServiceDesc.ServiceName,
			policy: customers.CustomersPolicy(), allows: customers.CustomersPolicy().Allows, reason: customerserr.Reason,
			start: func(c credentials.TransportCredentials) stopper {
				return customers.NewGRPCServer(customersv1.UnimplementedCustomerServiceServer{},
					customers.ServerOptions{Credentials: c, Policy: customers.CustomersPolicy(), Caller: customers.CertService, Logger: quiet()})
			},
		},
		{
			name: "payments", service: paymentsv1.PaymentService_ServiceDesc.ServiceName,
			policy: payments.PaymentsPolicy(), allows: payments.PaymentsPolicy().Allows, reason: paymentserr.Reason,
			start: func(c credentials.TransportCredentials) stopper {
				return payments.NewGRPCServer(paymentsv1.UnimplementedPaymentServiceServer{},
					payments.ServerOptions{Credentials: c, Policy: payments.PaymentsPolicy(), Caller: payments.CertService, Logger: quiet()})
			},
		},
	}
}

type rpc struct {
	full   string // /pkg.Service/Method
	input  protoreflect.MessageDescriptor
	stream bool
}

// rpcsOf lists every method of a registered protobuf service.
func rpcsOf(t *testing.T, service string) []rpc {
	t.Helper()
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		t.Fatalf("find %s: %v", service, err)
	}
	sd := d.(protoreflect.ServiceDescriptor)
	var out []rpc
	for i := 0; i < sd.Methods().Len(); i++ {
		m := sd.Methods().Get(i)
		out = append(out, rpc{full: "/" + service + "/" + string(m.Name()), input: m.Input(),
			stream: m.IsStreamingClient() || m.IsStreamingServer()})
	}
	return out
}

// allRPCs is the service's own methods plus the standard health service,
// which NewGRPCServer registers and the policy covers.
func allRPCs(t *testing.T, tg target) []rpc {
	return append(rpcsOf(t, tg.service), rpcsOf(t, healthpb.Health_ServiceDesc.ServiceName)...)
}

// certsShServices reads the service list scripts/certs.sh issues
// certificates for, so the matrix covers exactly those callers.
func certsShServices(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("../../scripts/certs.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^SERVICES=\(([^)]*)\)`).FindSubmatch(b)
	if m == nil {
		t.Fatal("SERVICES not found in scripts/certs.sh")
	}
	return strings.Fields(string(m[1]))
}

type env struct {
	ca   *mtlstest.CA
	addr map[string]string // target name -> address
}

// start serves every target on a loopback port with the production options.
func start(t *testing.T, ca *mtlstest.CA, tgs []target) env {
	t.Helper()
	e := env{ca: ca, addr: map[string]string{}}
	for _, tg := range tgs {
		cfg, err := mtls.ServerConfig(ca.Issue(tg.name))
		if err != nil {
			t.Fatal(err)
		}
		srv := tg.start(credentials.NewTLS(cfg))
		e.addr[tg.name] = serve(t, srv)
	}
	return e
}

func serve(t *testing.T, srv stopper) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(ctx)
	})
	return ln.Addr().String()
}

func dial(t *testing.T, addr string, creds credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func clientCfg(t *testing.T, f mtls.Files, serverName string) *tls.Config {
	t.Helper()
	cfg, err := mtls.ClientConfig(f, serverName)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func callCtx() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	return metadata.AppendToOutgoingContext(ctx, "x-mizan-actor", "system:matrix", "x-mizan-client-id", "matrix"), cancel
}

// invoke calls r with an empty request, whatever its shape.
func invoke(conn *grpc.ClientConn, r rpc) error {
	ctx, cancel := callCtx()
	defer cancel()
	req := dynamicpb.NewMessage(r.input)
	if !r.stream {
		return conn.Invoke(ctx, r.full, req, dynamicpb.NewMessage(r.input))
	}
	// Server-streaming health Watch: the policy answers on the first receive.
	ss, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, r.full)
	if err != nil {
		return err
	}
	if err := ss.SendMsg(req); err != nil {
		return err
	}
	if err := ss.CloseSend(); err != nil {
		return err
	}
	return ss.RecvMsg(dynamicpb.NewMessage(healthpb.File_grpc_health_v1_health_proto.Messages().ByName("HealthCheckResponse")))
}

// TestPolicyCoversEveryRPC is the guard the issue asks for: every RPC in
// each service descriptor (and the health service) has a policy row, and
// no row names an RPC that does not exist.
func TestPolicyCoversEveryRPC(t *testing.T) {
	for _, tg := range targets() {
		t.Run(tg.name, func(t *testing.T) {
			known := map[string]bool{
				"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo": true,
				"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo":      true,
			}
			for _, r := range allRPCs(t, tg) {
				known[r.full] = true
				if _, ok := tg.policy[r.full]; !ok {
					t.Errorf("%s has no policy row", r.full)
				}
			}
			for m, row := range tg.policy {
				if !known[m] {
					t.Errorf("policy row %s names no RPC", m)
				}
				if len(row) == 0 {
					t.Errorf("policy row %s allows nobody; delete the RPC or name a caller", m)
				}
			}
		})
	}
}

// TestPolicyCallersHaveCertificates: every service a policy names can get a
// certificate from scripts/certs.sh, so no row is unreachable in practice.
func TestPolicyCallersHaveCertificates(t *testing.T) {
	issued := certsShServices(t)
	for _, tg := range targets() {
		for m, row := range tg.policy {
			for _, svc := range row {
				if svc != "*" && !slices.Contains(issued, svc) {
					t.Errorf("%s: %s allows %q, which scripts/certs.sh issues no certificate for", tg.name, m, svc)
				}
			}
		}
	}
}

func TestPlatformRequiresTLS13(t *testing.T) {
	ca := mtlstest.NewCA(t, "ca")
	f := ca.Issue("ledger")
	s, err := mtls.ServerConfig(f)
	if err != nil {
		t.Fatal(err)
	}
	c := clientCfg(t, f, "ledger")
	if s.MinVersion != tls.VersionTLS13 || c.MinVersion != tls.VersionTLS13 {
		t.Errorf("min versions: server %x, client %x, want TLS 1.3", s.MinVersion, c.MinVersion)
	}
	if s.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Errorf("ClientAuth = %v", s.ClientAuth)
	}
}

// TestStaffAPIRows: the staff API (certificate "staffapi") may call exactly
// the RPCs the console's screens use, and nothing else on any backend. Notably
// not RevealCustomerPii, ListPayees or any write to money.
func TestStaffAPIRows(t *testing.T) {
	want := map[string][]string{
		"customers": {"GetCustomer", "GetKycStatus", "GetCustomerLimits", "ListScreeningCases", "ResolveScreeningMatch",
			"ApproveScreeningDismissal", "RequestCustomerChange", "ApproveCustomerChange", "RejectCustomerChange", "ListCustomerChanges"},
		"payments": {"GetPayment", "ListPayments"},
		"ledger":   {"GetAccount", "ListEntries"},
	}
	for _, tg := range targets() {
		var got []string
		for m, row := range tg.policy {
			if slices.Contains(row, "staffapi") {
				got = append(got, m[strings.LastIndex(m, "/")+1:])
			}
		}
		slices.Sort(got)
		exp := slices.Clone(want[tg.name])
		slices.Sort(exp)
		if !slices.Equal(got, exp) {
			t.Errorf("%s: staffapi may call %v, want %v", tg.name, got, exp)
		}
	}
}

// TestMatrix: every server x every caller certificate x every RPC.
func TestMatrix(t *testing.T) {
	ca := mtlstest.NewCA(t, "Mizan Test CA")
	tgs := targets()
	e := start(t, ca, tgs)
	callers := append(certsShServices(t), intruder)

	cells := 0
	for _, tg := range tgs {
		rpcs := allRPCs(t, tg)
		for _, caller := range callers {
			conn := dial(t, e.addr[tg.name], credentials.NewTLS(clientCfg(t, ca.Issue(caller), tg.name)))
			for _, r := range rpcs {
				cells++
				t.Run(tg.name+"/"+caller+"/"+r.full, func(t *testing.T) {
					err := invoke(conn, r)
					code := status.Code(err)
					if tg.allows(r.full, caller) {
						if code == codes.PermissionDenied || code == codes.Unauthenticated || code == codes.Unavailable {
							t.Fatalf("allowed caller refused: %v", err)
						}
						// Past the authz layer: a stub answers UNIMPLEMENTED
						// (health answers OK), which proves it reached the handler.
						want := codes.Unimplemented
						if strings.HasPrefix(r.full, "/grpc.health.") {
							want = codes.OK
						}
						if code != want {
							t.Errorf("code = %v, want %v (err %v)", code, want, err)
						}
						return
					}
					if code != codes.PermissionDenied || tg.reason(err) != "RPC_NOT_ALLOWED" {
						t.Errorf("not allowed, got %v (reason %q), want PERMISSION_DENIED RPC_NOT_ALLOWED", err, tg.reason(err))
					}
				})
			}
		}
	}
	t.Logf("matrix: %d servers x %d callers; %d cells (server x caller x RPC)", len(tgs), len(callers), cells)
}

// TestTransportRefusals: connections that must never reach a handler.
func TestTransportRefusals(t *testing.T) {
	ca := mtlstest.NewCA(t, "Mizan Test CA")
	other := mtlstest.NewCA(t, "Other CA")
	tgs := targets()
	e := start(t, ca, tgs)

	for _, tg := range tgs {
		addr := e.addr[tg.name]
		good := ca.Issue("payments")
		health := rpc{full: healthpb.Health_Check_FullMethodName, input: healthpb.File_grpc_health_v1_health_proto.Messages().ByName("HealthCheckRequest")}

		noCert := clientCfg(t, good, tg.name)
		noCert.Certificates = nil

		foreign := clientCfg(t, other.Issue("payments"), tg.name)
		foreign.RootCAs = clientCfg(t, good, tg.name).RootCAs // trusts the server; its own certificate is from another CA

		expired := clientCfg(t, ca.IssueWith("payments", mtlstest.Options{Expired: true}), tg.name)

		wrongName := clientCfg(t, good, "not-"+tg.name)

		tls12 := clientCfg(t, good, tg.name)
		tls12.MinVersion, tls12.MaxVersion = tls.VersionTLS12, tls.VersionTLS12

		cases := map[string]credentials.TransportCredentials{
			"no client certificate":       credentials.NewTLS(noCert),
			"certificate from another CA": credentials.NewTLS(foreign),
			"expired client certificate":  credentials.NewTLS(expired),
			"wrong server name":           credentials.NewTLS(wrongName),
			"TLS 1.2 only":                credentials.NewTLS(tls12),
			"plaintext":                   insecure.NewCredentials(),
		}
		for name, creds := range cases {
			t.Run(tg.name+"/"+name, func(t *testing.T) {
				err := invoke(dial(t, addr, creds), health)
				if status.Code(err) != codes.Unavailable {
					t.Errorf("err = %v, want UNAVAILABLE (connection refused)", err)
				}
			})
		}

		// A server presenting an expired certificate is refused by the client.
		t.Run(tg.name+"/expired server certificate", func(t *testing.T) {
			exp := mtlstest.NewCA(t, "Mizan Test CA")
			cfg, err := mtls.ServerConfig(exp.IssueWith(tg.name, mtlstest.Options{Expired: true}))
			if err != nil {
				t.Fatal(err)
			}
			addr := serve(t, tg.start(credentials.NewTLS(cfg)))
			err = invoke(dial(t, addr, credentials.NewTLS(clientCfg(t, exp.Issue("payments"), tg.name))), health)
			if status.Code(err) != codes.Unavailable {
				t.Errorf("err = %v, want UNAVAILABLE", err)
			}
		})

		// Valid chain, but the identity is not a service name: the server
		// completes the handshake and then refuses every call, health too.
		t.Run(tg.name+"/URI SAN certificate", func(t *testing.T) {
			f := ca.IssueWith("payments", mtlstest.Options{URIs: []string{"spiffe://mizan/ns/payments"}})
			err := invoke(dial(t, addr, credentials.NewTLS(clientCfg(t, f, tg.name))), health)
			if status.Code(err) != codes.Unauthenticated {
				t.Errorf("err = %v, want UNAUTHENTICATED", err)
			}
		})
		t.Run(tg.name+"/CN is not a service name", func(t *testing.T) {
			f := ca.Issue("Not A Service")
			err := invoke(dial(t, addr, credentials.NewTLS(clientCfg(t, f, tg.name))), health)
			if status.Code(err) != codes.Unauthenticated {
				t.Errorf("err = %v, want UNAUTHENTICATED", err)
			}
		})
	}
}

// TestDeniedCallWritesNothing runs the real ledger over mTLS against a
// database: aml may not OpenAccount, and nothing is written; prove may, as
// the control showing the same request would have written.
func TestDeniedCallWritesNothing(t *testing.T) {
	ldb := ledgertest.New(t)
	ca := mtlstest.NewCA(t, "Mizan Test CA")
	cfg, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	svc := ledger.New(store.New(ldb.App), ledger.CertIdentity{}, quiet())
	addr := serve(t, ledger.NewGRPCServer(svc, ledger.ServerOptions{
		Credentials: credentials.NewTLS(cfg), Policy: ledger.LedgerPolicy(), Caller: ledger.CertService, Logger: quiet()}))
	client := func(cn string) ledgerv1.LedgerServiceClient {
		return ledgerv1.NewLedgerServiceClient(dial(t, addr, credentials.NewTLS(clientCfg(t, ca.Issue(cn), "ledger"))))
	}
	count := func() int {
		var n int
		if err := ldb.Owner.QueryRow(context.Background(), `SELECT count(*) FROM ledger.accounts`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	req := &ledgerv1.OpenAccountRequest{Code: "settlement:matrix:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"}
	ctx, cancel := callCtx()
	defer cancel()

	before := count()
	for _, cn := range []string{"aml", "payments", "statements", "eod", intruder} {
		_, err := client(cn).OpenAccount(ctx, req)
		if status.Code(err) != codes.PermissionDenied || ledgererr.Reason(err) != "RPC_NOT_ALLOWED" {
			t.Errorf("%s: err = %v", cn, err)
		}
	}
	if after := count(); after != before {
		t.Fatalf("denied calls wrote %d account rows", after-before)
	}
	if _, err := client("prove").OpenAccount(ctx, req); err != nil {
		t.Fatalf("control: prove OpenAccount: %v", err)
	}
	if after := count(); after != before+1 {
		t.Errorf("control wrote %d rows, want 1", after-before)
	}
}

// TestReconciliationFeedOnlyRecon pins the one cross-customer bulk read of
// payments (#141 item 3) to the recon certificate: every other identity
// scripts/certs.sh issues (api, console — which staffapi presents —, prove
// and the rest) and an unknown one are refused at the authz layer, over
// mutual TLS, before any handler runs.
func TestReconciliationFeedOnlyRecon(t *testing.T) {
	onlyCaller(t, "payments", "recon", rpc{full: paymentsv1.PaymentService_ListPaymentsForReconciliation_FullMethodName,
		input: (&paymentsv1.ListPaymentsForReconciliationRequest{}).ProtoReflect().Descriptor()})
}

// TestResolveAccountOnlyPayments pins customers' lookup of an account by
// IBAN to the payments certificate: it answers whether an IBAN is a Mizan
// customer's, so nobody else (another bank on the rail included) may ask.
func TestResolveAccountOnlyPayments(t *testing.T) {
	onlyCaller(t, "customers", "payments", rpc{full: customersv1.CustomerService_ResolveAccount_FullMethodName,
		input: (&customersv1.ResolveAccountRequest{}).ProtoReflect().Descriptor()})
}

// onlyCaller checks that r on server is allowed to exactly one certificate:
// the policy row is [caller], and every other identity scripts/certs.sh
// issues, and one it does not, is refused over mutual TLS.
func onlyCaller(t *testing.T, server, allowed string, r rpc) {
	t.Helper()
	ca := mtlstest.NewCA(t, "Mizan Test CA")
	var tg target
	for _, x := range targets() {
		if x.name == server {
			tg = x
		}
	}
	e := start(t, ca, []target{tg})
	if row := tg.policy[r.full]; len(row) != 1 || row[0] != allowed {
		t.Fatalf("policy row %v, want exactly [%s]", row, allowed)
	}
	for _, caller := range append(certsShServices(t), intruder) {
		conn := dial(t, e.addr[server], credentials.NewTLS(clientCfg(t, ca.Issue(caller), server)))
		err := invoke(conn, r)
		if caller == allowed {
			if status.Code(err) != codes.Unimplemented { // the stub handler: past authz
				t.Errorf("%s: %v", caller, err)
			}
			continue
		}
		if status.Code(err) != codes.PermissionDenied || tg.reason(err) != "RPC_NOT_ALLOWED" {
			t.Errorf("%s: %v, want PERMISSION_DENIED RPC_NOT_ALLOWED", caller, err)
		}
	}
}
