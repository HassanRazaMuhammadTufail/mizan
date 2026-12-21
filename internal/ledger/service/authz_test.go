package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"os"
	"sort"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
)

// verifiedAs returns a context whose peer presented, and had verified, a
// certificate for name.
func verifiedAs(t *testing.T, ca *mtlstest.CA, name string, kv ...string) context.Context {
	t.Helper()
	b, err := os.ReadFile(ca.Issue(name).Cert)
	if err != nil {
		t.Fatal(err)
	}
	blk, _ := pem.Decode(b)
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	ctx := peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{
		State: tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}},
	}})
	return metadata.NewIncomingContext(ctx, metadata.Pairs(kv...))
}

func TestCertIdentity(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	id, err := CertIdentity{}.Identity(verifiedAs(t, ca, "payments", ActorHeader, "customer:42"))
	if err != nil || id.Service != "payments" || id.Actor != "customer:42" {
		t.Fatalf("id = %+v, err = %v", id, err)
	}
	// A header that agrees with the certificate is accepted.
	id, err = CertIdentity{}.Identity(verifiedAs(t, ca, "payments", ServiceHeader, "payments", ActorHeader, "system:eod"))
	if err != nil || id.Service != "payments" {
		t.Fatalf("agreeing header: id = %+v, err = %v", id, err)
	}

	unverified := peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{}})
	plaintext := peer.NewContext(context.Background(), &peer.Peer{})
	for name, ctx := range map[string]context.Context{
		"no peer":               metadata.NewIncomingContext(context.Background(), metadata.Pairs(ServiceHeader, "payments", ActorHeader, "customer:42")),
		"plaintext peer":        metadata.NewIncomingContext(plaintext, metadata.Pairs(ServiceHeader, "payments", ActorHeader, "customer:42")),
		"no verified chain":     metadata.NewIncomingContext(unverified, metadata.Pairs(ActorHeader, "customer:42")),
		"claims other service":  verifiedAs(t, ca, "payments", ServiceHeader, "customers", ActorHeader, "customer:42"),
		"claims service twice":  verifiedAs(t, ca, "payments", ServiceHeader, "payments", ServiceHeader, "customers", ActorHeader, "customer:42"),
		"no actor":              verifiedAs(t, ca, "payments"),
		"bad actor":             verifiedAs(t, ca, "payments", ActorHeader, "bob"),
		"certificate not named": verifiedAs(t, ca, "Not A Service", ActorHeader, "customer:42"),
	} {
		_, err := CertIdentity{}.Identity(ctx)
		if status.Code(err) != codes.Unauthenticated || ledgererr.Reason(err) != "IDENTITY_MISSING" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestLedgerPolicy(t *testing.T) {
	p := LedgerPolicy()
	m := func(name string) string { return "/mizan.ledger.v1.LedgerService/" + name }
	for _, c := range []struct {
		svc, method string
		want        bool
	}{
		{"payments", m("Post"), true},
		{"payments", m("CreateHold"), true},
		{"payments", m("SettleHold"), true},
		{"payments", m("VoidHold"), true},
		{"payments", m("Reverse"), true},
		{"payments", m("GetAccount"), true},
		{"payments", m("ListEntries"), true},
		{"payments", m("OpenAccount"), false},
		{"cards", m("Post"), true},
		{"cards", m("CreateHold"), true},
		{"cards", m("SettleHold"), true},
		{"cards", m("VoidHold"), true},
		{"cards", m("Reverse"), true},
		{"cards", m("GetAccount"), true},
		{"cards", m("ListEntries"), false},
		{"cards", m("OpenAccount"), false},
		{"cards", m("RequestAccountChange"), false},
		{"cards", m("ApproveAccountChange"), false},
		{"cards", m("CancelAccountChange"), false},
		{"cards", m("GetBusinessDay"), false},
		{"cards", m("CloseBusinessDay"), false},
		{"cards", m("ListAccounts"), false},
		{"payments", m("ApproveAccountChange"), false},
		{"customers", m("OpenAccount"), true},
		{"customers", m("GetAccount"), true},
		{"customers", m("RequestAccountChange"), true},
		{"customers", m("ApproveAccountChange"), true},
		{"customers", m("Post"), false},
		{"customers", m("Reverse"), false},
		{"product", m("Post"), true},
		{"product", m("OpenAccount"), true},
		{"product", m("ListEntries"), true},
		{"product", m("CreateHold"), false},
		{"aml", m("GetAccount"), true},
		{"aml", m("ListEntries"), true},
		{"aml", m("Post"), false},
		{"aml", m("OpenAccount"), false},
		{"aml", m("RequestAccountChange"), false},
		{"statements", m("GetAccount"), true},
		{"statements", m("ListEntries"), true},
		{"statements", m("Post"), false},
		{"statements", m("CreateHold"), false},
		{"statements", m("OpenAccount"), false},
		{"statements", m("RequestAccountChange"), false},
		{"customers", m("CancelAccountChange"), true},
		{"customers", m("GetBusinessDay"), false},
		{"customers", m("CloseBusinessDay"), false},
		{"customers", m("ListAccounts"), false},
		{"product", m("GetBusinessDay"), true},
		{"product", m("CloseBusinessDay"), false},
		{"product", m("ListAccounts"), false},
		{"product", m("CancelAccountChange"), false},
		{"statements", m("GetBusinessDay"), true},
		{"statements", m("ListAccounts"), true},
		{"statements", m("CloseBusinessDay"), false},
		{"payments", m("GetBusinessDay"), false},
		{"payments", m("CloseBusinessDay"), false},
		{"payments", m("ListAccounts"), false},
		{"payments", m("CancelAccountChange"), false},
		{"aml", m("ListAccounts"), false},
		{"aml", m("CloseBusinessDay"), false},
		{"eod", m("GetBusinessDay"), true},
		{"eod", m("CloseBusinessDay"), true},
		{"eod", m("ListAccounts"), true},
		{"eod", m("GetAccount"), false},
		{"eod", m("ListEntries"), false},
		{"eod", m("Post"), false},
		{"eod", m("CreateHold"), false},
		{"eod", m("Reverse"), false},
		{"eod", m("OpenAccount"), false},
		{"eod", m("RequestAccountChange"), false},
		{"eod", m("ApproveAccountChange"), false},
		{"eod", m("CancelAccountChange"), false},
		{"ledger", m("CloseBusinessDay"), false},
		{"intruder", m("GetBusinessDay"), false},
		{"ledger", m("Post"), false},
		{"simulators", m("Post"), false},
		{"intruder", m("GetAccount"), false},
		{"staffapi", m("GetAccount"), true},
		{"staffapi", m("ListEntries"), true},
		{"staffapi", m("Post"), false},
		{"staffapi", m("OpenAccount"), false},
		{"staffapi", m("CreateHold"), false},
		{"staffapi", m("Reverse"), false},
		{"staffapi", m("RequestAccountChange"), false},
		{"staffapi", m("ApproveAccountChange"), false},
		{"staffapi", m("GetBusinessDay"), false},
		{"staffapi", m("CloseBusinessDay"), false},
		{"staffapi", m("ListAccounts"), false},
		{"intruder", "/grpc.health.v1.Health/Check", true},
		{"payments", "/mizan.ledger.v1.LedgerService/NotARealMethod", false},
		{"prove", "/some.Other/Method", false},
	} {
		if got := p.Allows(c.method, c.svc); got != c.want {
			t.Errorf("%s calling %s: allowed = %v, want %v", c.svc, c.method, got, c.want)
		}
	}
	for _, d := range ledgerv1.LedgerService_ServiceDesc.Methods {
		if !p.Allows(m(d.MethodName), "prove") {
			t.Errorf("prove may not call %s", d.MethodName)
		}
	}
}

// TestReconPolicy checks the recon caller against every ledger RPC: the
// three reads and Post and Reverse (for recon_suspense), nothing else.
func TestReconPolicy(t *testing.T) {
	p := LedgerPolicy()
	allowed := map[string]bool{"GetAccount": true, "ListEntries": true, "GetBusinessDay": true, "Post": true, "Reverse": true}
	for _, d := range ledgerv1.LedgerService_ServiceDesc.Methods {
		m := "/mizan.ledger.v1.LedgerService/" + d.MethodName
		if got := p.Allows(m, "recon"); got != allowed[d.MethodName] {
			t.Errorf("recon calling %s: allowed = %v, want %v", d.MethodName, got, allowed[d.MethodName])
		}
	}
	if !p.Allows("/grpc.health.v1.Health/Check", "recon") {
		t.Error("recon may not call the health check")
	}
}

// TestPolicyCoversEveryRPC makes the policy and the server agree: every
// method the server serves has its own row (so a new RPC is neither
// silently open nor silently closed), and every row names a method that
// exists (so a renamed RPC does not leave a dead row behind).
func TestPolicyCoversEveryRPC(t *testing.T) {
	p := LedgerPolicy()
	srv := NewGRPCServer(ledgerv1.UnimplementedLedgerServiceServer{}, ServerOptions{
		Reflection: true, Policy: p, Logger: slog.New(slog.DiscardHandler),
	})
	served := map[string]bool{}
	for name, info := range srv.GetServiceInfo() {
		for _, m := range info.Methods {
			served["/"+name+"/"+m.Name] = true
		}
	}
	if len(ledgerv1.LedgerService_ServiceDesc.Methods) == 0 || len(served) < len(ledgerv1.LedgerService_ServiceDesc.Methods) {
		t.Fatalf("served = %v", served)
	}
	var missing, stale []string
	for m := range served {
		if _, ok := p[m]; !ok {
			missing = append(missing, m)
		}
	}
	for m, row := range p {
		if !served[m] {
			stale = append(stale, m)
		}
		if len(row) == 0 {
			t.Errorf("%s has an empty row; delete it or name a caller", m)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) > 0 {
		t.Errorf("served but not in the policy: %v", missing)
	}
	if len(stale) > 0 {
		t.Errorf("in the policy but not served: %v", stale)
	}
}

// The wire string of ERROR_REASON_RPC_NOT_ALLOWED, spelled out so a rename
// of the enum cannot silently change what callers see.
const rpcNotAllowed = "RPC_NOT_ALLOWED"

func TestAuthorizeInterceptors(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	p := LedgerPolicy()
	called := false
	handler := func(context.Context, any) (any, error) { called = true; return "ok", nil }
	post := &grpc.UnaryServerInfo{FullMethod: ledgerv1.LedgerService_Post_FullMethodName}

	_, err := AuthorizeUnary(p, CertService)(verifiedAs(t, ca, "aml"), nil, post, handler)
	if status.Code(err) != codes.PermissionDenied || called {
		t.Fatalf("aml Post: err = %v, called = %v", err, called)
	}
	info := errorInfo(t, err)
	if info.GetReason() != rpcNotAllowed || info.GetDomain() != ledgererr.Domain ||
		info.GetMetadata()["service"] != "aml" || info.GetMetadata()["method"] != post.FullMethod {
		t.Errorf("error info = %v", info)
	}

	if _, err := AuthorizeUnary(p, CertService)(verifiedAs(t, ca, "payments"), nil, post, handler); err != nil || !called {
		t.Errorf("payments Post: err = %v, called = %v", err, called)
	}

	called = false
	_, err = AuthorizeUnary(p, CertService)(context.Background(), nil, post, handler)
	if status.Code(err) != codes.Unauthenticated || called {
		t.Errorf("no peer: err = %v, called = %v", err, called)
	}

	watch := &grpc.StreamServerInfo{FullMethod: "/grpc.health.v1.Health/Watch", IsServerStream: true}
	streamed := false
	sh := func(any, grpc.ServerStream) error { streamed = true; return nil }
	if err := AuthorizeStream(p, CertService)(nil, fakeStream{ctx: verifiedAs(t, ca, "intruder")}, watch, sh); err != nil || !streamed {
		t.Errorf("health watch by a verified unknown service: err = %v", err)
	}
	refl := &grpc.StreamServerInfo{FullMethod: "/some.Unknown/Stream"}
	if err := AuthorizeStream(p, CertService)(nil, fakeStream{ctx: verifiedAs(t, ca, "prove")}, refl, sh); status.Code(err) != codes.PermissionDenied {
		t.Errorf("unknown stream: err = %v", err)
	}
}

func errorInfo(t *testing.T, err error) *errdetails.ErrorInfo {
	t.Helper()
	st, _ := status.FromError(err)
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info
		}
	}
	t.Fatalf("no ErrorInfo in %v", err)
	return nil
}

type fakeStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f fakeStream) Context() context.Context { return f.ctx }
