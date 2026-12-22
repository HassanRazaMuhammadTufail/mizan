package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	staffv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/staff/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func pubPEM(t *testing.T) []byte {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func base() map[string]string {
	return map[string]string{ //nolint:gosec // G101: file paths and addresses, no secrets
		"STAFF_TOKEN_ISSUER":   "https://localhost:8543/realms/mizan-staff",
		"STAFF_TOKEN_KEY_FILE": "/run/secrets/realm.pub",
		"CUSTOMERS_ADDR":       "customers:9090",
		"PAYMENTS_ADDR":        "payments:9090",
		"LEDGER_ADDR":          "ledger:9090",
		"AML_ADDR":             "aml:9090",
		"TLS_CERT_FILE":        "/c", "TLS_KEY_FILE": "/k", "TLS_CA_FILE": "/ca",
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	key := pubPEM(t)
	read := func(p string) ([]byte, error) {
		if p == "/run/secrets/realm.pub" {
			return key, nil
		}
		return nil, os.ErrNotExist
	}
	c, err := loadConfig(env(base()), read)
	if err != nil {
		t.Fatal(err)
	}
	if c.Audience != "mizan-staff-api" || c.MaxLifetime != 5*time.Minute || len(c.Callers) != 1 || c.Callers[0] != "console" ||
		c.Ledger.ServerName != "ledger" || c.Aml.ServerName != "aml" || c.Aml.Addr != "aml:9090" || c.Insecure || c.TLS.CA != "/ca" {
		t.Fatalf("config = %+v", c)
	}
}

func TestLoadConfigRefuses(t *testing.T) {
	read := func(string) ([]byte, error) { return nil, os.ErrNotExist }
	_, err := loadConfig(env(map[string]string{}), read)
	if err == nil {
		t.Fatal("empty environment accepted")
	}
	for _, want := range []string{"STAFF_TOKEN_ISSUER", "STAFF_TOKEN_KEY_FILE", "CUSTOMERS_ADDR", "PAYMENTS_ADDR", "LEDGER_ADDR", "AML_ADDR", "TLS_CERT_FILE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
	m := base()
	m["STAFF_TOKEN_MAX_LIFETIME"] = "1h"
	m["STAFF_TOKEN_ISSUER"] = "http://keycloak/realms/mizan-staff"
	m["STAFF_ALLOWED_CALLERS"] = " , "
	_, err = loadConfig(env(m), func(string) ([]byte, error) { return []byte("x"), nil })
	for _, want := range []string{"STAFF_TOKEN_MAX_LIFETIME", "STAFF_TOKEN_ISSUER", "STAFF_ALLOWED_CALLERS"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
}

func TestSetupRefusesABadKey(t *testing.T) {
	m := base()
	m["GRPC_INSECURE_FOR_TESTS"] = "true"
	c, err := loadConfig(env(m), func(string) ([]byte, error) { return []byte("not a key"), nil })
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = setup(c, slog.New(slog.NewTextHandler(io.Discard, nil)), otel.Disabled())
	if err == nil || !strings.Contains(err.Error(), "STAFF_TOKEN_KEY_FILE") {
		t.Fatalf("err = %v", err)
	}
}

func TestSetupInsecure(t *testing.T) {
	m := base()
	m["GRPC_INSECURE_FOR_TESTS"] = "true"
	key := pubPEM(t)
	c, err := loadConfig(env(m), func(string) ([]byte, error) { return key, nil })
	if err != nil {
		t.Fatal(err)
	}
	gs, conns, err := setup(c, slog.New(slog.NewTextHandler(io.Discard, nil)), otel.Disabled())
	if err != nil {
		t.Fatal(err)
	}
	defer gs.Stop()
	if len(conns) != 4 {
		t.Fatalf("%d backend connections", len(conns))
	}
	for _, cn := range conns {
		if err := cn.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Fatal(err)
		}
	}
	if _, ok := gs.GetServiceInfo()["mizan.staff.v1.StaffService"]; !ok {
		t.Fatal("staff service not registered")
	}
}

// Tracing is off unless TRACING_ENDPOINT is set, and a bad endpoint stops the start.
func TestConfigTracing(t *testing.T) {
	load := func(endpoint string) (staffConfig, error) {
		m := base()
		if endpoint != "" {
			m["TRACING_ENDPOINT"] = endpoint
		}
		return loadConfig(env(m), func(string) ([]byte, error) { return []byte("x"), nil })
	}
	c, err := load("")
	if err != nil || c.Tracing.Endpoint != "" {
		t.Fatalf("default: %+v, %v", c.Tracing, err)
	}
	if c, err = load("otel:4317"); err != nil || c.Tracing.Endpoint != "otel:4317" {
		t.Errorf("set: %+v, %v", c.Tracing, err)
	}
	if _, err = load("http://otel"); err == nil || !strings.Contains(err.Error(), "TRACING_ENDPOINT") {
		t.Errorf("bad endpoint: %v", err)
	}
}

// With tracing on, the server and the backend connections setup builds are
// traced: a call has a server span of its own trace, linked to the caller's,
// and each backend connection makes client spans.
func TestSetupTraces(t *testing.T) {
	m := base()
	m["GRPC_INSECURE_FOR_TESTS"] = "true"
	key := pubPEM(t)
	c, err := loadConfig(env(m), func(string) ([]byte, error) { return key, nil })
	if err != nil {
		t.Fatal(err)
	}
	listen := func() net.Listener {
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	tracing, exp := oteltest.New(serviceName)
	backends := grpc.NewServer(tracing.ServerOptions()...)
	healthpb.RegisterHealthServer(backends, health.NewServer())
	bln := listen()
	go func() { _ = backends.Serve(bln) }()
	t.Cleanup(backends.Stop)
	for _, b := range []*backend{&c.Customers, &c.Payments, &c.Ledger, &c.Aml} {
		b.Addr = bln.Addr().String()
	}
	gs, conns, err := setup(c, slog.New(slog.DiscardHandler), tracing)
	if err != nil {
		t.Fatal(err)
	}
	ln := listen()
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	for _, cn := range conns {
		exp.Reset()
		oteltest.HealthCall(t, tracing.TracerProvider(), exp, cn)
		_ = cn.Close()
	}

	exp.Reset()
	cc, err := grpc.NewClient(ln.Addr().String(), append(tracing.DialOptions(), grpc.WithTransportCredentials(insecure.NewCredentials()))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	if _, err := staffv1.NewStaffServiceClient(cc).GetCustomer(t.Context(), &staffv1.GetCustomerRequest{}); err == nil {
		t.Fatal("a call without a token was accepted")
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		for _, s := range exp.GetSpans() {
			if s.SpanKind == trace.SpanKindServer {
				if s.Parent.IsValid() || len(s.Links) != 1 {
					t.Errorf("the server span joined the caller's trace: parent %v, %d links", s.Parent, len(s.Links))
				}
				return
			}
		}
	}
	t.Fatal("no server span")
}
