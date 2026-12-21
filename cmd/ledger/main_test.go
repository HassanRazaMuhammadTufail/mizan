package main

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/worker"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

func noFiles(string) ([]byte, error) { return nil, errors.New("no files") }

var tlsEnv = map[string]string{"TLS_CERT_FILE": "/c/ledger.crt", "TLS_KEY_FILE": "/c/ledger.key", "TLS_CA_FILE": "/c/ca.crt"}

func with(base map[string]string, kv ...string) map[string]string {
	m := map[string]string{}
	for k, v := range base {
		m[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func TestConfigDefaults(t *testing.T) {
	c, err := loadLedgerConfig(env(tlsEnv), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if c.Insecure || c.TLS.Cert != "/c/ledger.crt" || c.TLS.CA != "/c/ca.crt" || c.Transit != nil || c.GRPCAddr != ":9090" {
		t.Errorf("config = %+v", c)
	}
	cut, ok := c.DayClose.(worker.Cutoff)
	if !ok || cut.Hour != 24 || cut.Minute != 0 || cut.Location.String() != "Asia/Dubai" {
		t.Errorf("day close = %#v", c.DayClose)
	}
}

func TestConfigRefusesToStartWithoutTLS(t *testing.T) {
	_, err := loadLedgerConfig(env(map[string]string{}), noFiles)
	for _, v := range []string{"TLS_CERT_FILE", "TLS_KEY_FILE", "TLS_CA_FILE"} {
		if err == nil || !strings.Contains(err.Error(), v) {
			t.Errorf("err = %v, want %s missing", err, v)
		}
	}
	c, err := loadLedgerConfig(env(map[string]string{"GRPC_INSECURE_FOR_TESTS": "true"}), noFiles)
	if err != nil || !c.Insecure {
		t.Errorf("insecure: %+v, %v", c, err)
	}
}

func TestConfigDayCloseAndSealer(t *testing.T) {
	c, err := loadLedgerConfig(env(with(tlsEnv, "DAY_CLOSE_EVERY", "5m", "OPENBAO_ADDR", "http://openbao:8200",
		"OPENBAO_TOKEN", "t", "OPENBAO_ALLOW_PLAINTEXT", "true")), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := c.DayClose.(worker.Every); !ok || time.Duration(e) != 5*time.Minute {
		t.Errorf("day close = %#v", c.DayClose)
	}
	if c.Transit == nil || c.Transit.Addr != "http://openbao:8200" || !c.Transit.AllowPlaintext {
		t.Errorf("transit = %v", c.Transit)
	}
	c, err = loadLedgerConfig(env(with(tlsEnv, "DAY_CLOSE_CUTOFF", "18:00")), noFiles)
	if cut, ok := c.DayClose.(worker.Cutoff); err != nil || !ok || cut.Hour != 18 {
		t.Errorf("cut-off: %#v, %v", c.DayClose, err)
	}
	for name, kv := range map[string][]string{
		"both schedules":        {"DAY_CLOSE_EVERY", "5m", "DAY_CLOSE_CUTOFF", "18:00"},
		"bad cut-off":           {"DAY_CLOSE_CUTOFF", "25:00"},
		"bad every":             {"DAY_CLOSE_EVERY", "soon"},
		"openbao without token": {"OPENBAO_ADDR", "https://openbao:8200"},
		"bad insecure flag":     {"GRPC_INSECURE_FOR_TESTS", "yes please"},
	} {
		if _, err := loadLedgerConfig(env(with(tlsEnv, kv...)), noFiles); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestConfigManualDayClose(t *testing.T) {
	c, err := loadLedgerConfig(env(with(tlsEnv, "DAY_CLOSE_MANUAL", "true")), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.DayClose.(worker.Manual); !ok || !c.CloseAhead {
		t.Errorf("manual: day close = %#v, close ahead %t", c.DayClose, c.CloseAhead)
	}
	// A demo day is not tied to the calendar either.
	c, err = loadLedgerConfig(env(with(tlsEnv, "DAY_CLOSE_EVERY", "30s", "DAY_CLOSE_MANUAL", "false")), noFiles)
	if _, ok := c.DayClose.(worker.Every); err != nil || !ok || !c.CloseAhead {
		t.Errorf("every: day close = %#v, close ahead %t, %v", c.DayClose, c.CloseAhead, err)
	}
	// The wall-clock cut-off keeps CloseBusinessDay to today or earlier.
	c, err = loadLedgerConfig(env(with(tlsEnv, "DAY_CLOSE_MANUAL", "")), noFiles)
	if _, ok := c.DayClose.(worker.Cutoff); err != nil || !ok || c.CloseAhead {
		t.Errorf("cut-off: day close = %#v, close ahead %t, %v", c.DayClose, c.CloseAhead, err)
	}
	for name, kv := range map[string][]string{
		"manual and every":  {"DAY_CLOSE_MANUAL", "true", "DAY_CLOSE_EVERY", "30s"},
		"manual and cutoff": {"DAY_CLOSE_MANUAL", "true", "DAY_CLOSE_CUTOFF", "18:00"},
		"bad manual":        {"DAY_CLOSE_MANUAL", "sometimes"},
	} {
		if _, err := loadLedgerConfig(env(with(tlsEnv, kv...)), noFiles); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTransport(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ca := mtlstest.NewCA(t, "test CA")
	opts, id, err := transport(ledgerConfig{TLS: ca.Issue("ledger")}, log)
	if err != nil || opts.Credentials == nil || opts.Policy == nil {
		t.Fatalf("mtls: %+v, %v", opts, err)
	}
	if _, ok := id.(service.CertIdentity); !ok {
		t.Errorf("identity = %T", id)
	}
	f := ca.Issue("ledger")
	f.CA += ".missing"
	if _, _, err := transport(ledgerConfig{TLS: f}, log); err == nil {
		t.Error("missing CA accepted")
	}
	opts, id, err = transport(ledgerConfig{Insecure: true}, log)
	if err != nil || opts.Credentials != nil || opts.Policy == nil {
		t.Fatalf("insecure: %+v, %v", opts, err)
	}
	if _, ok := id.(service.MetadataIdentity); !ok {
		t.Errorf("identity = %T", id)
	}
}

func TestConfigPublisher(t *testing.T) {
	c, err := loadLedgerConfig(env(tlsEnv), noFiles)
	if err != nil || c.Publisher.enabled() {
		t.Fatalf("default: publishing on (%+v) or %v", c.Publisher, err)
	}
	c, err = loadLedgerConfig(env(with(tlsEnv, "OUTBOX_DATABASE_URL", "postgres://p@db/ledger", "KAFKA_BROKERS", "k1:9093, k2:9093")), noFiles)
	if err != nil || !c.Publisher.enabled() || len(c.Publisher.Brokers) != 2 || c.Publisher.ServerName != "kafka" {
		t.Fatalf("publisher = %+v, %v", c.Publisher, err)
	}
	for _, kv := range [][]string{{"OUTBOX_DATABASE_URL", "postgres://p@db/ledger"}, {"KAFKA_BROKERS", "k1:9093"}} {
		if _, err := loadLedgerConfig(env(with(tlsEnv, kv...)), noFiles); err == nil || !strings.Contains(err.Error(), "go together") {
			t.Errorf("%s alone: %v", kv[0], err)
		}
	}
}

func TestPublisherOffKeepsEvents(t *testing.T) {
	done, err := startPublisher(t.Context(), "ledger", publisherConfig{}, mtlstest.NewCA(t, "ca").Issue("ledger"), false,
		nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	<-done // returns at once: nothing to run, nothing dropped
}

// Tracing is off unless TRACING_ENDPOINT is set, and a bad endpoint stops the start.
func TestConfigTracing(t *testing.T) {
	c, err := loadLedgerConfig(env(tlsEnv), noFiles)
	if err != nil || c.Tracing.Endpoint != "" {
		t.Fatalf("default: %+v, %v", c.Tracing, err)
	}
	c, err = loadLedgerConfig(env(with(tlsEnv, "TRACING_ENDPOINT", "otel:4317")), noFiles)
	if err != nil || c.Tracing.Endpoint != "otel:4317" {
		t.Errorf("set: %+v, %v", c.Tracing, err)
	}
	if _, err = loadLedgerConfig(env(with(tlsEnv, "TRACING_ENDPOINT", "http://otel")), noFiles); err == nil ||
		!strings.Contains(err.Error(), "TRACING_ENDPOINT") {
		t.Errorf("bad endpoint: %v", err)
	}
}
