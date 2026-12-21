package main

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken/usertokentest"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := m[p]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("no such file")
	}
}

var base = map[string]string{ //nolint:gosec // file paths, not credentials
	"TLS_CERT_FILE": "/c/customers.crt", "TLS_KEY_FILE": "/c/customers.key", "TLS_CA_FILE": "/c/ca.crt",
	"OPENBAO_ADDR": "https://openbao:8200", "OPENBAO_TOKEN_FILE": "/run/secrets/openbao_customers_token",
	"LEDGER_ADDR": "ledger:9090", "SCREENING_UN_LIST_FILE": "/lists/un.xml", "SCREENING_PEP_LIST_FILE": "/lists/pep.csv",
	"CUSTOMER_TOKEN_ISSUER": "mizan-customer-idp-demo", "CUSTOMER_TOKEN_KEY_FILE": "/run/secrets/customer_idp_rsa_pub",
	"CUSTOMER_TOKEN_AUDIENCE": "mizan-customer-api",
}

var secretFiles = map[string]string{
	"/run/secrets/openbao_customers_token": "fake-token-for-tests\n",
	"/run/secrets/customer_idp_rsa_pub":    customerKeyPEM(),
}

// customerKeyPEM is a throwaway customer identity provider's public key.
func customerKeyPEM() string {
	i, err := usertokentest.New()
	if err != nil {
		panic(err)
	}
	b, err := i.PublicPEM()
	if err != nil {
		panic(err)
	}
	return string(b)
}

// The customer plane's token is verified again here (defence in depth):
// without the issuer and key the service does not start, and the identity
// it uses carries the verifier.
func TestConfigCustomerToken(t *testing.T) {
	kv := map[string]string{}
	for k, v := range base {
		if !strings.HasPrefix(k, "CUSTOMER_TOKEN_") {
			kv[k] = v
		}
	}
	_, err := loadCustomersConfig(env(kv), files(secretFiles))
	if err == nil || !strings.Contains(err.Error(), "CUSTOMER_TOKEN_ISSUER") || !strings.Contains(err.Error(), "CUSTOMER_TOKEN_KEY_FILE") ||
		!strings.Contains(err.Error(), "CUSTOMER_TOKEN_AUDIENCE") {
		t.Fatalf("started without the customer token key: %v", err)
	}
	for name, bad := range map[string]map[string]string{
		"unreadable key": {"CUSTOMER_TOKEN_KEY_FILE": "/nowhere"},
		"not a key":      {"CUSTOMER_TOKEN_KEY_FILE": "/run/secrets/openbao_customers_token"}, //nolint:gosec // a file path, not a credential
		"long lifetime":  {"CUSTOMER_TOKEN_MAX_LIFETIME": "1h"},
	} {
		kv := map[string]string{}
		for k, v := range base {
			kv[k] = v
		}
		for k, v := range bad {
			kv[k] = v
		}
		if _, err := loadCustomersConfig(env(kv), files(secretFiles)); err == nil || !strings.Contains(err.Error(), "CUSTOMER_TOKEN_") {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	c, err := loadCustomersConfig(env(base), files(secretFiles))
	if err != nil {
		t.Fatal(err)
	}
	v := c.CustomerTokens
	if v == nil || v.Key == nil || v.Issuer != "mizan-customer-idp-demo" || v.Audience != "mizan-customer-api" || v.MaxLifetime != usertoken.DefaultMaxLifetime {
		t.Fatalf("verifier = %+v", v)
	}
	c.TLS = mtlstest.NewCA(t, "ca").Issue("customers")
	_, id, err := transport(c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if ci, ok := id.(service.CertIdentity); err != nil || !ok || ci.CustomerTokens != v {
		t.Fatalf("identity %#v, err %v: want CertIdentity with the verifier", id, err)
	}
}

func TestConfigDefaults(t *testing.T) {
	c, err := loadCustomersConfig(env(base), files(secretFiles))
	if err != nil {
		t.Fatal(err)
	}
	if c.Insecure || c.TLS.Cert != "/c/customers.crt" || c.GRPCAddr != ":9090" || c.Reflection {
		t.Errorf("config = %+v", c)
	}
	if c.ScreeningLists.UN != "/lists/un.xml" || c.ScreeningLists.PEP != "/lists/pep.csv" ||
		c.ScreeningReloadEvery != 15*time.Minute || c.ScreeningRescreenOnLoad {
		t.Errorf("screening config = %+v", c)
	}
	if c.LedgerAddr != "ledger:9090" || c.LedgerServerName != "ledger" || c.MaintenanceEvery != 30*time.Second ||
		c.ChangeTTL != 24*time.Hour || c.RevealDailyCap != service.DefaultRevealDailyCap {
		t.Errorf("ledger config = %+v", c)
	}
	if c.Transit.Addr != "https://openbao:8200" || c.Transit.Token != "fake-token-for-tests" || c.Transit.PIIKey != "customers-pii" {
		t.Errorf("transit = %v", c.Transit)
	}
}

func TestConfigNeedsTLSAndOpenBao(t *testing.T) {
	_, err := loadCustomersConfig(env(map[string]string{}), files(nil))
	if err == nil {
		t.Fatal("started without TLS or OpenBao")
	}
	for _, name := range []string{"TLS_CERT_FILE", "TLS_KEY_FILE", "TLS_CA_FILE", "OPENBAO_ADDR", "OPENBAO_TOKEN", "LEDGER_ADDR",
		"SCREENING_UN_LIST_FILE", "SCREENING_PEP_LIST_FILE"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
}

func TestConfigInsecureNeedsNoTLS(t *testing.T) {
	kv := map[string]string{"GRPC_INSECURE_FOR_TESTS": "true", "OPENBAO_ADDR": "http://openbao:8200", //nolint:gosec // a file path, not a credential
		"OPENBAO_TOKEN_FILE": "/run/secrets/openbao_customers_token", "LEDGER_ADDR": "ledger:9090",
		"SCREENING_UN_LIST_FILE": "/lists/un.xml", "SCREENING_PEP_LIST_FILE": "/lists/pep.csv"}
	c, err := loadCustomersConfig(env(kv), files(secretFiles))
	if err != nil || !c.Insecure {
		t.Fatalf("config %+v, err %v", c, err)
	}
	opts, id, err := transport(c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := id.(service.MetadataIdentity); !ok || opts.Policy == nil || opts.Credentials != nil {
		t.Fatalf("insecure transport: %+v %T", opts, id)
	}
}

func TestConfigRejectsBadValues(t *testing.T) {
	kv := map[string]string{}
	for k, v := range base {
		kv[k] = v
	}
	kv["GRPC_REFLECTION"] = "maybe"
	kv["LOG_LEVEL"] = "loud"
	kv["MAINTENANCE_INTERVAL"] = "soon"
	kv["SCREENING_RELOAD_INTERVAL"] = "10s"
	kv["CHANGE_REQUEST_TTL"] = "1000h"
	kv["PII_REVEAL_DAILY_CAP"] = "0"
	_, err := loadCustomersConfig(env(kv), files(secretFiles))
	if err == nil || !strings.Contains(err.Error(), "GRPC_REFLECTION") || !strings.Contains(err.Error(), "LOG_LEVEL") ||
		!strings.Contains(err.Error(), "MAINTENANCE_INTERVAL") || !strings.Contains(err.Error(), "SCREENING_RELOAD_INTERVAL") ||
		!strings.Contains(err.Error(), "CHANGE_REQUEST_TTL") || !strings.Contains(err.Error(), "PII_REVEAL_DAILY_CAP") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigErrorNeverPrintsTheToken(t *testing.T) {
	c, err := loadCustomersConfig(env(base), files(secretFiles))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	slog.New(slog.NewJSONHandler(&b, nil)).Info("x", "config", c.Transit)
	if strings.Contains(b.String(), "fake-token-for-tests") {
		t.Fatalf("token logged: %s", b.String())
	}
}

func TestConfigPublisher(t *testing.T) {
	c, err := loadCustomersConfig(env(base), files(secretFiles))
	if err != nil || c.Publisher.enabled() {
		t.Fatalf("default: publishing on (%+v) or %v", c.Publisher, err)
	}
	on := map[string]string{"OUTBOX_DATABASE_URL": "postgres://p@db/customers", "KAFKA_BROKERS": "k1:9093, k2:9093"}
	c, err = loadCustomersConfig(env(merge(base, on)), files(secretFiles))
	if err != nil || !c.Publisher.enabled() || len(c.Publisher.Brokers) != 2 || c.Publisher.ServerName != "kafka" {
		t.Fatalf("publisher = %+v, %v", c.Publisher, err)
	}
	for k, v := range on {
		if _, err := loadCustomersConfig(env(merge(base, map[string]string{k: v})), files(secretFiles)); err == nil ||
			!strings.Contains(err.Error(), "go together") {
			t.Errorf("%s alone: %v", k, err)
		}
	}
}

func merge(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range []map[string]string{a, b} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func TestPublisherOffKeepsEvents(t *testing.T) {
	done, err := startPublisher(t.Context(), "customers", publisherConfig{}, mtlstest.NewCA(t, "ca").Issue("customers"), false, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	<-done // returns at once: nothing to run, nothing dropped
}

// Tracing is off unless TRACING_ENDPOINT is set, and a bad endpoint stops the start.
func TestConfigTracing(t *testing.T) {
	with := func(k, v string) map[string]string {
		m := map[string]string{k: v}
		for bk, bv := range base {
			m[bk] = bv
		}
		return m
	}
	c, err := loadCustomersConfig(env(base), files(secretFiles))
	if err != nil || c.Tracing.Endpoint != "" {
		t.Fatalf("default: %+v, %v", c.Tracing, err)
	}
	c, err = loadCustomersConfig(env(with("TRACING_ENDPOINT", "otel:4317")), files(secretFiles))
	if err != nil || c.Tracing.Endpoint != "otel:4317" {
		t.Errorf("set: %+v, %v", c.Tracing, err)
	}
	if _, err = loadCustomersConfig(env(with("TRACING_ENDPOINT", "http://otel")), files(secretFiles)); err == nil ||
		!strings.Contains(err.Error(), "TRACING_ENDPOINT") {
		t.Errorf("bad endpoint: %v", err)
	}
}
