package main

import (
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken/usertokentest"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

// customerKey is a throwaway customer identity provider's public key, the
// one file every config here can read.
var customerKey = func() []byte {
	i, err := usertokentest.New()
	if err != nil {
		panic(err)
	}
	b, err := i.PublicPEM()
	if err != nil {
		panic(err)
	}
	return b
}()

func noFiles(p string) ([]byte, error) {
	if p == "/run/secrets/customer_idp_rsa_pub" {
		return customerKey, nil
	}
	return nil, errors.New("no such file")
}

var base = map[string]string{ //nolint:gosec // file paths, not credentials
	"TLS_CERT_FILE": "/c/payments.crt", "TLS_KEY_FILE": "/c/payments.key", "TLS_CA_FILE": "/c/ca.crt",
	"LEDGER_ADDR": "ledger:9090", "CUSTOMERS_ADDR": "customers:9090",
	"CUSTOMER_TOKEN_ISSUER": "mizan-customer-idp-demo", "CUSTOMER_TOKEN_KEY_FILE": "/run/secrets/customer_idp_rsa_pub",
	"CUSTOMER_TOKEN_AUDIENCE": "mizan-customer-api",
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
	_, err := loadPaymentsConfig(env(kv), noFiles)
	if err == nil || !strings.Contains(err.Error(), "CUSTOMER_TOKEN_ISSUER") || !strings.Contains(err.Error(), "CUSTOMER_TOKEN_KEY_FILE") ||
		!strings.Contains(err.Error(), "CUSTOMER_TOKEN_AUDIENCE") {
		t.Fatalf("started without the customer token key: %v", err)
	}
	for name, bad := range map[string]map[string]string{
		"unreadable key": {"CUSTOMER_TOKEN_KEY_FILE": "/nowhere"},
		"long lifetime":  {"CUSTOMER_TOKEN_MAX_LIFETIME": "1h"},
	} {
		if _, err := loadPaymentsConfig(env(with(bad)), noFiles); err == nil || !strings.Contains(err.Error(), "CUSTOMER_TOKEN_") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	c, err := loadPaymentsConfig(env(base), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if v := c.CustomerTokens; v == nil || v.Key == nil || v.Issuer != "mizan-customer-idp-demo" || v.Audience != "mizan-customer-api" {
		t.Fatalf("verifier = %+v", v)
	}
}

func with(kv map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range kv {
		out[k] = v
	}
	return out
}

func TestConfigDefaults(t *testing.T) {
	c, err := loadPaymentsConfig(env(base), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if c.Insecure || c.TLS.Cert != "/c/payments.crt" || c.GRPCAddr != ":9090" || c.Reflection {
		t.Errorf("config = %+v", c)
	}
	if c.LedgerServerName != "ledger" || c.CustomersServerName != "customers" || c.Lease != 30*time.Second ||
		c.CallTimeout != 15*time.Second || c.RecoveryEvery != 30*time.Second {
		t.Errorf("config = %+v", c)
	}
}

func TestConfigNeedsTLSAndPeers(t *testing.T) {
	_, err := loadPaymentsConfig(env(map[string]string{}), noFiles)
	if err == nil {
		t.Fatal("started without TLS or peers")
	}
	for _, name := range []string{"TLS_CERT_FILE", "TLS_KEY_FILE", "TLS_CA_FILE", "LEDGER_ADDR", "CUSTOMERS_ADDR"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
}

func TestConfigInsecureNeedsNoTLS(t *testing.T) {
	c, err := loadPaymentsConfig(env(map[string]string{"GRPC_INSECURE_FOR_TESTS": "true",
		"LEDGER_ADDR": "ledger:9090", "CUSTOMERS_ADDR": "customers:9090"}), noFiles)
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
	if creds, err := clientTransport(c, "ledger"); err != nil || creds != nil {
		t.Fatalf("insecure client transport: %v %v", creds, err)
	}
}

func TestConfigRejectsBadValues(t *testing.T) {
	_, err := loadPaymentsConfig(env(with(map[string]string{"GRPC_REFLECTION": "maybe", "LOG_LEVEL": "loud",
		"IDEMPOTENCY_LEASE": "soon", "RECOVERY_INTERVAL": "10ms"})), noFiles)
	for _, name := range []string{"GRPC_REFLECTION", "LOG_LEVEL", "IDEMPOTENCY_LEASE", "RECOVERY_INTERVAL"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("err = %v, want it to name %s", err, name)
		}
	}
	_, err = loadPaymentsConfig(env(with(map[string]string{"IDEMPOTENCY_LEASE": "10s", "CALL_TIMEOUT": "20s"})), noFiles)
	if err == nil || !strings.Contains(err.Error(), "CALL_TIMEOUT") {
		t.Fatalf("a call timeout longer than the lease was accepted: %v", err)
	}
}

func TestConfigRailOptional(t *testing.T) {
	c, err := loadPaymentsConfig(env(base), noFiles)
	if err != nil || c.Rail.URL != "" {
		t.Fatalf("rail configured without RAIL_URL: %+v %v", c.Rail, err)
	}
	_, err = loadPaymentsConfig(env(with(map[string]string{"RAIL_URL": "https://rail:8443"})), noFiles)
	for _, name := range []string{"RAIL_BIC", "RAIL_SETTLEMENT_ACCOUNT_ID", "COUNTERPARTY_REF_KEY"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("err = %v, want it to name %s", err, name)
		}
	}
	c, err = loadPaymentsConfig(env(with(map[string]string{"RAIL_URL": "https://rail:8443", "RAIL_BIC": "MIZNAEA0XXX",
		"RAIL_SETTLEMENT_ACCOUNT_ID": "01890a5d-ac96-774b-bcce-b302099a8057", "COUNTERPARTY_REF_KEY": refKey})), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if c.Rail.ServerName != "simulators" || c.Rail.PeerName != "simulators" || c.Rail.CallbackAddr != ":8443" ||
		c.Rail.SubmitTimeout != 5*time.Second || c.Rail.TLS != c.TLS || c.Rail.Service.BIC != "MIZNAEA0XXX" ||
		c.CounterpartyRefKey != refKey {
		t.Fatalf("rail config %+v", c.Rail)
	}
	_, err = loadPaymentsConfig(env(with(map[string]string{"RAIL_URL": "https://rail:8443", "RAIL_BIC": "MIZNAEA0XXX",
		"RAIL_SETTLEMENT_ACCOUNT_ID": "nope", "RAIL_SUBMIT_TIMEOUT": "20s", "COUNTERPARTY_REF_KEY": "short"})), noFiles)
	for _, name := range []string{"RAIL_SETTLEMENT_ACCOUNT_ID", "RAIL_SUBMIT_TIMEOUT", "COUNTERPARTY_REF_KEY"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("err = %v, want it to name %s", err, name)
		}
	}
}

// refKey is a test counterparty reference key, long enough.
const refKey = "test-only-counterparty-reference-key-0123456789" //nolint:gosec // a test value

func TestConfigPublisher(t *testing.T) {
	c, err := loadPaymentsConfig(env(base), noFiles)
	if err != nil || c.Publisher.enabled() {
		t.Fatalf("default: publishing on (%+v) or %v", c.Publisher, err)
	}
	c, err = loadPaymentsConfig(env(with(map[string]string{"OUTBOX_DATABASE_URL": "postgres://p@db/payments",
		"KAFKA_BROKERS": "k1:9093, k2:9093"})), noFiles)
	if err != nil || !c.Publisher.enabled() || len(c.Publisher.Brokers) != 2 || c.Publisher.ServerName != "kafka" {
		t.Fatalf("publisher = %+v, %v", c.Publisher, err)
	}
	for _, kv := range []map[string]string{{"OUTBOX_DATABASE_URL": "postgres://p@db/payments"}, {"KAFKA_BROKERS": "k1:9093"}} {
		if _, err := loadPaymentsConfig(env(with(kv)), noFiles); err == nil || !strings.Contains(err.Error(), "go together") {
			t.Errorf("%v alone: %v", kv, err)
		}
	}
}

func TestPublisherOffKeepsEvents(t *testing.T) {
	done, err := startPublisher(t.Context(), "payments", publisherConfig{}, mtls.Files{}, true,
		nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	<-done // returns at once: nothing to run, nothing dropped
}

func TestConfigFraud(t *testing.T) {
	c, err := loadPaymentsConfig(env(base), noFiles)
	if err != nil || c.Fraud.StepUpTTL != 10*time.Minute || c.Fraud.MockStepUpCode != "" ||
		c.Fraud.Rules.NewPayeeCap.Cap != 1_000_000 || c.Fraud.Rules.Version() != fraud.DefaultConfig().Version() {
		t.Fatalf("defaults %+v %v", c.Fraud, err)
	}
	eng, su, err := fraudDeps(c.Fraud, nil)
	if err != nil || eng == nil || su != nil {
		t.Fatalf("the mocked step-up is wired without FRAUD_MOCK_STEP_UP: %v %v %v", eng, su, err)
	}
	c, err = loadPaymentsConfig(env(with(map[string]string{"FRAUD_NEW_PAYEE_CAP": "500000", "FRAUD_STEP_UP_TTL": "5m",
		"FRAUD_MOCK_STEP_UP": "true", "FRAUD_MOCK_STEP_UP_CODE": "123456"})), noFiles)
	if err != nil || c.Fraud.Rules.NewPayeeCap.Cap != 500_000 || c.Fraud.StepUpTTL != 5*time.Minute || c.Fraud.MockStepUpCode != "123456" {
		t.Fatalf("%+v %v", c.Fraud, err)
	}
	if _, su, err = fraudDeps(c.Fraud, nil); err != nil || su == nil {
		t.Fatalf("mocked step-up not wired: %v", err)
	}
	_, err = loadPaymentsConfig(env(with(map[string]string{"FRAUD_NEW_PAYEE_CAP": "0", "FRAUD_STEP_UP_TTL": "1ms",
		"FRAUD_MOCK_STEP_UP": "true"})), noFiles)
	for _, name := range []string{"FRAUD_NEW_PAYEE_CAP", "FRAUD_STEP_UP_TTL", "FRAUD_MOCK_STEP_UP_CODE"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("err = %v, want it to name %s", err, name)
		}
	}
}

func TestConfigPayeesAndInbound(t *testing.T) {
	c, err := loadPaymentsConfig(env(base), noFiles)
	if err != nil || c.PayeeCoolingOff != time.Hour || c.ScreeningUNList != "" {
		t.Fatalf("defaults %+v %v", c, err)
	}
	c, err = loadPaymentsConfig(env(with(map[string]string{"PAYEE_COOLING_OFF": "0s", "SCREENING_UN_LIST": "/lists/un.xml"})), noFiles)
	if err != nil || c.PayeeCoolingOff != 0 || c.ScreeningUNList != "/lists/un.xml" {
		t.Fatalf("%+v %v", c, err)
	}
	_, err = loadPaymentsConfig(env(with(map[string]string{"PAYEE_COOLING_OFF": "-1h"})), noFiles)
	if err == nil || !strings.Contains(err.Error(), "PAYEE_COOLING_OFF") {
		t.Fatalf("a negative cooling-off was accepted: %v", err)
	}
	rail := map[string]string{"RAIL_URL": "https://rail:8443", "RAIL_BIC": "MIZNAEA0XXX",
		"RAIL_SETTLEMENT_ACCOUNT_ID": "01890a5d-ac96-774b-bcce-b302099a8057",
		"RAIL_SUSPENSE_ACCOUNT_ID":   "01890a5d-ac96-774b-bcce-b302099a8058", "COUNTERPARTY_REF_KEY": refKey}
	c, err = loadPaymentsConfig(env(with(rail)), noFiles)
	if err != nil || c.Rail.Service.SuspenseAccountID.String() != "01890a5d-ac96-774b-bcce-b302099a8058" {
		t.Fatalf("suspense %+v %v", c.Rail.Service, err)
	}
	rail["RAIL_SUSPENSE_ACCOUNT_ID"] = "nope"
	if _, err = loadPaymentsConfig(env(with(rail)), noFiles); err == nil || !strings.Contains(err.Error(), "RAIL_SUSPENSE_ACCOUNT_ID") {
		t.Fatalf("a bad suspense account was accepted: %v", err)
	}
}

// Tracing is off unless TRACING_ENDPOINT is set, and a bad endpoint stops the start.
func TestConfigTracing(t *testing.T) {
	c, err := loadPaymentsConfig(env(with(nil)), noFiles)
	if err != nil || c.Tracing.Endpoint != "" {
		t.Fatalf("default: %+v, %v", c.Tracing, err)
	}
	c, err = loadPaymentsConfig(env(with(map[string]string{"TRACING_ENDPOINT": "otel:4317"})), noFiles)
	if err != nil || c.Tracing.Endpoint != "otel:4317" {
		t.Errorf("set: %+v, %v", c.Tracing, err)
	}
	if _, err = loadPaymentsConfig(env(with(map[string]string{"TRACING_ENDPOINT": "http://otel"})), noFiles); err == nil ||
		!strings.Contains(err.Error(), "TRACING_ENDPOINT") {
		t.Errorf("bad endpoint: %v", err)
	}
}

// TestInboundWiring: what this command builds from its settings credits
// inbound payments only with the rail, the suspense account and the sanctions
// list all set; without any one of them they are stored, and the warning
// names what is missing.
func TestInboundWiring(t *testing.T) {
	const list = "../../internal/screening/testdata/un_list.xml"
	full := map[string]string{"RAIL_URL": "https://rail:8443", "RAIL_BIC": "MIZNAEA0XXX",
		"RAIL_SETTLEMENT_ACCOUNT_ID": "01900000-0000-7000-8000-000000000001",
		"RAIL_SUSPENSE_ACCOUNT_ID":   "01900000-0000-7000-8000-000000000002",
		"COUNTERPARTY_REF_KEY":       refKey, "SCREENING_UN_LIST": list}
	for name, tc := range map[string]struct {
		without string
		missing []string
	}{
		"everything set":        {"", nil},
		"no suspense account":   {"RAIL_SUSPENSE_ACCOUNT_ID", []string{"RAIL_SUSPENSE_ACCOUNT_ID"}},
		"screening not set":     {"SCREENING_UN_LIST", []string{"SCREENING_UN_LIST"}},
		"no rail, so no config": {"RAIL_URL", []string{"RAIL_URL", "RAIL_SUSPENSE_ACCOUNT_ID"}},
	} {
		t.Run(name, func(t *testing.T) {
			kv := with(full)
			delete(kv, tc.without)
			pc, err := loadPaymentsConfig(env(kv), noFiles)
			if err != nil {
				t.Fatal(err)
			}
			if got := inboundMissing(pc); !slices.Equal(got, tc.missing) {
				t.Fatalf("missing %v, want %v", got, tc.missing)
			}
			customers, conn, err := customersclient.Dial("customers:9090", nil) // lazy: never dialled
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			deps := service.Deps{Store: (*store.Store)(nil), Ledger: (*ledgerclient.Client)(nil), Identity: service.MetadataIdentity{}}
			if err := customersDeps(&deps, pc, customers, slog.New(slog.DiscardHandler)); err != nil {
				t.Fatal(err)
			}
			if pc.Rail.URL != "" {
				rc, err := railclient.New(pc.Rail.URL, &tls.Config{MinVersion: tls.VersionTLS13}, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				deps.Rail, deps.RailConfig = rc, pc.Rail.Service
			}
			svc, err := service.New(deps)
			if err != nil {
				t.Fatal(err)
			}
			if svc.InboundEnabled() != (tc.missing == nil) {
				t.Fatalf("inbound enabled %v with %v missing", svc.InboundEnabled(), tc.missing)
			}
		})
	}

	// A list that is configured but cannot be read stops the start: it never
	// becomes "no screening".
	pc, err := loadPaymentsConfig(env(with(map[string]string{"SCREENING_UN_LIST": "/nowhere.xml"})), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if err := customersDeps(&service.Deps{}, pc, nil, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("started without the configured sanctions list")
	}
}
