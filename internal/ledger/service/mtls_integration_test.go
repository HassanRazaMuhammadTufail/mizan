package service_test

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
)

// tlsLedger serves svc over a real TCP listener with the production
// options: mutual TLS, CertIdentity, LedgerPolicy. It returns the address.
func tlsLedger(t *testing.T, ca *mtlstest.CA, svc ledgerv1.LedgerServiceServer) string {
	t.Helper()
	cfg, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	srv := service.NewGRPCServer(svc, service.ServerOptions{
		Credentials: credentials.NewTLS(cfg),
		Policy:      service.LedgerPolicy(),
		Caller:      service.CertService,
		Logger:      slog.New(slog.DiscardHandler),
	})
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

// dialTLS connects with cfg (from mtls.ClientConfig, possibly altered).
func dialTLS(t *testing.T, addr string, cfg *tls.Config) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func clientCfg(t *testing.T, f mtls.Files) *tls.Config {
	t.Helper()
	cfg, err := mtls.ClientConfig(f, "ledger")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func actor(a string, kv ...string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), append([]string{service.ActorHeader, a}, kv...)...)
}

// TestMTLSTransport needs no database: refused connections and calls never
// reach a handler, and an allowed call reaches the stub's Unimplemented.
func TestMTLSTransport(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	other := mtlstest.NewCA(t, "other CA")
	addr := tlsLedger(t, ca, ledgerv1.UnimplementedLedgerServiceServer{})
	payments := ca.Issue("payments")

	refused := map[string]*tls.Config{}
	noCert := clientCfg(t, payments)
	noCert.Certificates = nil
	refused["no client certificate"] = noCert
	foreign := clientCfg(t, other.Issue("payments"))
	foreign.RootCAs = clientCfg(t, payments).RootCAs // trusts the ledger; its own certificate is from another CA
	refused["certificate from another CA"] = foreign
	tls12 := clientCfg(t, payments)
	tls12.MinVersion, tls12.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	refused["TLS 1.2 client"] = tls12
	for name, cfg := range refused {
		t.Run(name, func(t *testing.T) {
			c := ledgerv1.NewLedgerServiceClient(dialTLS(t, addr, cfg))
			_, err := c.GetAccount(actor("system:test"), &ledgerv1.GetAccountRequest{AccountId: uuid.NewString()})
			if status.Code(err) != codes.Unavailable {
				t.Errorf("err = %v, want UNAVAILABLE (handshake refused)", err)
			}
		})
	}

	t.Run("aml calling Post is denied", func(t *testing.T) {
		c := ledgerv1.NewLedgerServiceClient(dialTLS(t, addr, clientCfg(t, ca.Issue("aml"))))
		_, err := c.Post(actor("system:test"), &ledgerv1.PostRequest{})
		if status.Code(err) != codes.PermissionDenied || ledgererr.Reason(err) != service.ReasonRPCNotAllowed {
			t.Errorf("err = %v", err)
		}
		// Its read-only calls pass the policy and reach the (stub) handler.
		_, err = c.GetAccount(actor("system:test"), &ledgerv1.GetAccountRequest{})
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("aml GetAccount: err = %v, want the stub's UNIMPLEMENTED", err)
		}
	})

	t.Run("unknown service is denied everything but health", func(t *testing.T) {
		conn := dialTLS(t, addr, clientCfg(t, ca.Issue("intruder")))
		_, err := ledgerv1.NewLedgerServiceClient(conn).GetAccount(actor("system:test"), &ledgerv1.GetAccountRequest{})
		if status.Code(err) != codes.PermissionDenied || ledgererr.Reason(err) != service.ReasonRPCNotAllowed {
			t.Errorf("GetAccount: err = %v", err)
		}
		h, err := healthpb.NewHealthClient(conn).Check(actor("system:test"), &healthpb.HealthCheckRequest{})
		if err != nil || h.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			t.Errorf("health: %v, %v", h, err)
		}
	})
}

// TestIntegrationMTLS runs the real service over mutual TLS against a
// migrated database.
func TestIntegrationMTLS(t *testing.T) {
	ldb := ledgertest.New(t)
	ca := mtlstest.NewCA(t, "test CA")
	svc := service.New(store.New(ldb.App), service.CertIdentity{}, slog.New(slog.DiscardHandler))
	addr := tlsLedger(t, ca, svc)
	prove := ledgerv1.NewLedgerServiceClient(dialTLS(t, addr, clientCfg(t, ca.Issue("prove"))))
	payments := ledgerv1.NewLedgerServiceClient(dialTLS(t, addr, clientCfg(t, ca.Issue("payments"))))

	open := func(r *ledgerv1.OpenAccountRequest) string {
		t.Helper()
		a, err := prove.OpenAccount(actor("system:test"), r)
		if err != nil {
			t.Fatalf("open %s: %v", r.GetCode(), err)
		}
		return a.GetId()
	}
	aani := open(&ledgerv1.OpenAccountRequest{Code: "settlement:mtls-aani:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"})
	cust := uuid.NewString()
	acct := open(&ledgerv1.OpenAccountRequest{Code: "cust:" + cust + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED", CustomerId: cust,
		ProductCode: "current", BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS})

	post := func(key string) *ledgerv1.PostRequest {
		return &ledgerv1.PostRequest{IdempotencyKey: key, Code: "payment_in",
			Entries: []*ledgerv1.Entry{leg(aani, debit, 5000), leg(acct, credit, 5000)}}
	}

	t.Run("payments posts, recorded as payments", func(t *testing.T) {
		tx, err := payments.Post(actor("system:mtls-test"), post("mtls-1"))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		var svcName, who string
		if err := ldb.Owner.QueryRow(context.Background(),
			`SELECT initiated_service, initiated_actor FROM ledger.transactions WHERE id = $1`, tx.GetId()).Scan(&svcName, &who); err != nil {
			t.Fatal(err)
		}
		if svcName != "payments" || who != "system:mtls-test" {
			t.Errorf("recorded as %s / %s", svcName, who)
		}
		a, err := payments.GetAccount(actor("system:mtls-test"), &ledgerv1.GetAccountRequest{AccountId: acct})
		if err != nil || a.GetPostedBalanceMinor() != 5000 {
			t.Errorf("get account: %v, %v", a, err)
		}
	})

	t.Run("payments claiming to be customers is refused", func(t *testing.T) {
		_, err := payments.Post(actor("system:mtls-test", service.ServiceHeader, "customers"), post("mtls-2"))
		if status.Code(err) != codes.Unauthenticated || ledgererr.Reason(err) != "IDENTITY_MISSING" {
			t.Errorf("err = %v", err)
		}
		if n := countRows(t, ldb, `SELECT count(*) FROM ledger.transactions WHERE idempotency_key = 'mtls-2'`); n != 0 {
			t.Errorf("%d transactions written", n)
		}
	})

	t.Run("payments naming itself is fine", func(t *testing.T) {
		if _, err := payments.Post(actor("system:mtls-test", service.ServiceHeader, "payments"), post("mtls-3")); err != nil {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("the database is the second line", func(t *testing.T) {
		// prove may call Post, but txn_codes allows payment_in only to payments.
		_, err := prove.Post(actor("system:mtls-test"), post("mtls-4"))
		if status.Code(err) != codes.PermissionDenied || ledgererr.Reason(err) != "CODE_NOT_ALLOWED" {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("aml calling Post is denied before the database", func(t *testing.T) {
		aml := ledgerv1.NewLedgerServiceClient(dialTLS(t, addr, clientCfg(t, ca.Issue("aml"))))
		_, err := aml.Post(actor("system:mtls-test"), post("mtls-5"))
		if status.Code(err) != codes.PermissionDenied || ledgererr.Reason(err) != service.ReasonRPCNotAllowed {
			t.Errorf("err = %v", err)
		}
		if _, err := aml.GetAccount(actor("system:mtls-test"), &ledgerv1.GetAccountRequest{AccountId: acct}); err != nil {
			t.Errorf("aml read: %v", err)
		}
	})
}

func countRows(t *testing.T, ldb ledgertest.DB, q string) int {
	t.Helper()
	var n int
	if err := ldb.Owner.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
