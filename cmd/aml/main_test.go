package main

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

func noFiles(string) ([]byte, error) { return nil, errors.New("no such file") }

var base = map[string]string{ //nolint:gosec // file paths, not credentials
	"TLS_CERT_FILE": "/c/aml.crt", "TLS_KEY_FILE": "/c/aml.key", "TLS_CA_FILE": "/c/ca.crt",
	"KAFKA_BROKERS": "kafka:9092, kafka2:9092",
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
	c, err := loadAmlConfig(env(base), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if c.Insecure || c.TLS.Cert != "/c/aml.crt" || c.GRPCAddr != ":9090" || c.Reflection {
		t.Errorf("config = %+v", c)
	}
	if len(c.Brokers) != 2 || c.Brokers[1] != "kafka2:9092" || c.KafkaServerName != "kafka" ||
		len(c.Topics) != 1 || c.Topics[0] != "payments.events.v1" || c.Group != "aml.alerts" {
		t.Errorf("config = %+v", c)
	}
	if c.Entity.RentityID != 0 {
		t.Errorf("no reporting entity by default: %+v", c.Entity)
	}
	if c.Batch != 500 || c.Interval != 500*time.Millisecond || c.Slack != 5*time.Second || c.Quiet != 2*time.Second {
		t.Errorf("config = %+v", c)
	}
}

func TestConfigNeedsTLSAndBrokers(t *testing.T) {
	_, err := loadAmlConfig(env(map[string]string{}), noFiles)
	if err == nil {
		t.Fatal("started without TLS or brokers")
	}
	for _, name := range []string{"TLS_CERT_FILE", "TLS_KEY_FILE", "TLS_CA_FILE", "KAFKA_BROKERS"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
}

func TestConfigRefuses(t *testing.T) {
	for name, kv := range map[string]map[string]string{
		"KAFKA_GROUP":      {"KAFKA_GROUP": "other.alerts"},
		"ENGINE_BATCH":     {"ENGINE_BATCH": "0"},
		"ENGINE_QUIET":     {"ENGINE_QUIET": "1ms"},
		"LOG_LEVEL":        {"LOG_LEVEL": "loud"},
		"GRPC_REFLECTION":  {"GRPC_REFLECTION": "maybe"},
		"GOAML_RENTITY_ID": {"GOAML_RENTITY_ID": "-1"},
	} {
		if _, err := loadAmlConfig(env(with(kv)), noFiles); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestInsecureNeedsNoTLS(t *testing.T) {
	c, err := loadAmlConfig(env(map[string]string{"GRPC_INSECURE_FOR_TESTS": "true", "KAFKA_BROKERS": "k:1"}), noFiles)
	if err != nil || !c.Insecure {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := kafkaTransport(c); err != nil {
		t.Fatal(err)
	}
}

func TestReportingEntity(t *testing.T) {
	c, err := loadAmlConfig(env(with(map[string]string{"GOAML_RENTITY_ID": "4021", "GOAML_RENTITY_BRANCH": "DXB"})), noFiles)
	if err != nil || c.Entity.RentityID != 4021 || c.Entity.RentityBranch != "DXB" {
		t.Fatalf("%+v %v", c.Entity, err)
	}
}

// Tracing is off unless TRACING_ENDPOINT is set, and a bad endpoint stops the start.
func TestConfigTracing(t *testing.T) {
	c, err := loadAmlConfig(env(base), noFiles)
	if err != nil || c.Tracing.Endpoint != "" {
		t.Fatalf("default: %+v, %v", c.Tracing, err)
	}
	c, err = loadAmlConfig(env(with(map[string]string{"TRACING_ENDPOINT": "otel:4317"})), noFiles)
	if err != nil || c.Tracing.Endpoint != "otel:4317" {
		t.Errorf("set: %+v, %v", c.Tracing, err)
	}
	if _, err = loadAmlConfig(env(with(map[string]string{"TRACING_ENDPOINT": "http://otel"})), noFiles); err == nil ||
		!strings.Contains(err.Error(), "TRACING_ENDPOINT") {
		t.Errorf("bad endpoint: %v", err)
	}
}

// TestRulesFile: unset means the defaults; a file overrides what it names,
// and the start-up line says which settings are in force.
func TestRulesFile(t *testing.T) {
	line := func(c amlConfig) string {
		var b bytes.Buffer
		logRules(slog.New(slog.NewJSONHandler(&b, nil)), c)
		return b.String()
	}
	c, err := loadAmlConfig(env(base), noFiles)
	if err != nil || c.Rules != rules.DefaultConfig() {
		t.Fatalf("unset: %+v, %v", c.Rules, err)
	}
	if got := line(c); !strings.Contains(got, `"source":"defaults"`) || !strings.Contains(got, c.Rules.Fingerprint()) {
		t.Errorf("log line: %s", got)
	}
	file := func(s string) func(string) ([]byte, error) {
		return func(name string) ([]byte, error) {
			if name != "/etc/aml/rules.json" {
				return nil, errors.New("no such file")
			}
			return []byte(s), nil
		}
	}
	set := env(with(map[string]string{"AML_RULES_FILE": "/etc/aml/rules.json"}))
	c, err = loadAmlConfig(set, file(`{"structuring": {"min_count": 4}}`))
	want := rules.DefaultConfig()
	want.Structuring.MinCount = 4
	if err != nil || c.Rules != want {
		t.Fatalf("set: %+v, %v", c.Rules, err)
	}
	if got := line(c); !strings.Contains(got, "structuring.min_count=4 (default 5)") || !strings.Contains(got, "/etc/aml/rules.json") ||
		!strings.Contains(got, want.Fingerprint()) {
		t.Errorf("log line: %s", got)
	}
	for _, tc := range []struct{ file, names string }{
		{`{"structuring": {"min_cuont": 4}}`, "structuring.min_cuont"},
		{`{"structuring": {"window": "7"}}`, "structuring.window"},
		{`{"structuring": {"min_count": 1}}`, "structuring.min_count"},
		{`{} {}`, "after the object"},
		{``, "empty"},
	} {
		if _, err := loadAmlConfig(set, file(tc.file)); err == nil || !strings.Contains(err.Error(), "AML_RULES_FILE") ||
			!strings.Contains(err.Error(), tc.names) {
			t.Errorf("%q: err = %v, want AML_RULES_FILE and %s", tc.file, err, tc.names)
		}
	}
	if _, err := loadAmlConfig(set, noFiles); err == nil || !strings.Contains(err.Error(), "AML_RULES_FILE") {
		t.Errorf("a missing file: %v", err)
	}
}
