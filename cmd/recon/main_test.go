package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

func noFile(string) ([]byte, error) { return nil, errors.New("no file") }

const validIBAN = "AE070331234567890123456"

func full() map[string]string {
	return map[string]string{"RECON_DATABASE_URL": "postgres://r", "PAYMENTS_ADDR": "payments:9090",
		"LEDGER_ADDR": "ledger:9090", "TLS_CERT_FILE": "/c", "TLS_KEY_FILE": "/k", "TLS_CA_FILE": "/a",
		"RAIL_URL": "https://rail:8443", "RAIL_TLS_CERT_FILE": "/rc", "RAIL_TLS_KEY_FILE": "/rk", "RAIL_TLS_CA_FILE": "/ra",
		"RAIL_STATEMENT_ACCOUNTS": " " + validIBAN + " ,", "RAIL_SETTLEMENT_ACCOUNT_ID": "0b5f8f1e-6f0e-4b8e-9f4a-2c1d3e4f5a6b"}
}

func TestConfig(t *testing.T) {
	_, err := loadConfig(env(nil), noFile, true)
	if err == nil {
		t.Fatal("loaded with nothing set")
	}
	for _, n := range []string{"RECON_DATABASE_URL", "PAYMENTS_ADDR", "LEDGER_ADDR", "RAIL_URL",
		"RAIL_SETTLEMENT_ACCOUNT_ID", "RAIL_TLS_CERT_FILE", "TLS_CERT_FILE"} {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error %q does not name %s", err, n)
		}
	}
	c, err := loadConfig(env(full()), noFile, true)
	if err != nil || len(c.Accounts) != 1 || c.Accounts[0] != validIBAN || c.LedgerServer != "ledger" || c.RailServer != "simulators" ||
		c.PaymentsAddr != "payments:9090" || c.PaymentsServer != "payments" {
		t.Fatalf("%+v %v", c, err)
	}
	// Without accounts recon reads the participant-wide statement (AED).
	wide := full()
	delete(wide, "RAIL_STATEMENT_ACCOUNTS")
	if c, err := loadConfig(env(wide), noFile, true); err != nil || len(c.Accounts) != 0 || c.StatementCurrency != "AED" {
		t.Fatalf("participant-wide config %+v %v", c, err)
	}
	// The payments database is no longer read: a leftover DSN is refused,
	// named, and never echoed.
	for _, k := range []string{"PAYMENTS_DATABASE_URL", "PAYMENTS_DATABASE_URL_FILE"} {
		old := full()
		old[k] = "postgres://secret@payments"
		if _, err := loadConfig(env(old), noFile, true); err == nil || !strings.Contains(err.Error(), k) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s set: %v", k, err)
		}
	}
	bad := full()
	bad["RAIL_STATEMENT_ACCOUNTS"] = "AE070331234567890123457"
	bad["RAIL_SETTLEMENT_ACCOUNT_ID"] = "x"
	_, err = loadConfig(env(bad), noFile, true)
	if err == nil || strings.Contains(err.Error(), "AE07") || !strings.Contains(err.Error(), "not a uuid") {
		t.Fatalf("bad config: %v", err)
	}
	if c, err := loadConfig(env(map[string]string{"RECON_DATABASE_URL": "postgres://r"}), noFile, false); err != nil || c.ReconURL != "postgres://r" {
		t.Fatalf("staff config %+v %v", c, err)
	}
}

func TestParse(t *testing.T) {
	s, err := parseStatus("resolve", []string{"-id", "x", "-actor", "user:ops-1", "-reason", "INC-1"})
	if err != nil || s.to != "resolved" {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := parseStatus("explain", []string{"-id", "x", "-actor", "user:ops-1"}); err == nil {
		t.Fatal("no reason accepted")
	}
	if _, err := parseDate("run", []string{"-date", "2026-02-30"}); err == nil {
		t.Fatal("bad date accepted")
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"run", "-date", "tomorrow"}, {"show"}, {"explain", "-id", "x"}, {"run", "-date", "2026-01-01"}} {
		if err := run(context.Background(), args, env(nil), noFile, &bytes.Buffer{}); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

func TestSuspenseArgs(t *testing.T) {
	now := time.Date(2026, 4, 20, 23, 0, 0, 0, time.UTC)
	a, err := parseSuspense([]string{"approve", "-id", "x", "-actor", "user:ops-2", "-reason", "INC-1"}, now)
	if err != nil || a.sub != "approve" || a.actor != "user:ops-2" {
		t.Fatalf("%+v %v", a, err)
	}
	a, err = parseSuspense([]string{"ageing"}, now)
	if err != nil || a.asOf.Format(time.DateOnly) != "2026-04-20" || a.flagAfter != 7 {
		t.Fatalf("%+v %v", a, err)
	}
	for _, args := range [][]string{nil, {"nope"}, {"approve", "-id", "x", "-actor", "user:a"}, {"propose", "-break", "x"},
		{"sync"}, {"ageing", "-flag-after", "-1"}, {"ageing", "-as-of", "soon"}} {
		if _, err := parseSuspense(args, now); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

func TestSuspenseConfig(t *testing.T) {
	kv := map[string]string{"RECON_DATABASE_URL": "postgres://r", "RAIL_SETTLEMENT_ACCOUNT_ID": "0b5f8f1e-6f0e-4b8e-9f4a-2c1d3e4f5a6b",
		"SUSPENSE_ACCOUNT_ID": "1b5f8f1e-6f0e-4b8e-9f4a-2c1d3e4f5a6b"}
	c, err := loadSuspenseConfig(env(kv), noFile, false)
	if err != nil || c.Currency != "AED" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := loadSuspenseConfig(env(kv), noFile, true); err == nil || !strings.Contains(err.Error(), "LEDGER_ADDR") {
		t.Fatalf("ledger settings: %v", err)
	}
	kv["SUSPENSE_ACCOUNT_ID"] = kv["RAIL_SETTLEMENT_ACCOUNT_ID"]
	kv["SUSPENSE_CURRENCY"] = "aed"
	if _, err := loadSuspenseConfig(env(kv), noFile, false); err == nil || !strings.Contains(err.Error(), "must differ") ||
		!strings.Contains(err.Error(), "ISO 4217") {
		t.Fatalf("bad config: %v", err)
	}
	if err := run(context.Background(), []string{"suspense", "list"}, env(nil), noFile, &bytes.Buffer{}); err == nil {
		t.Fatal("ran without configuration")
	}
}

// Tracing is off unless TRACING_ENDPOINT is set, and a bad endpoint stops the start.
func TestConfigTracing(t *testing.T) {
	load := func(endpoint string) (runConfig, error) {
		m := full()
		if endpoint != "" {
			m["TRACING_ENDPOINT"] = endpoint
		}
		return loadConfig(env(m), noFile, true)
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

// The suspense commands that call the ledger are traced too.
func TestSuspenseConfigTracing(t *testing.T) {
	kv := map[string]string{"RECON_DATABASE_URL": "postgres://r", "RAIL_SETTLEMENT_ACCOUNT_ID": "0b5f8f1e-6f0e-4b8e-9f4a-2c1d3e4f5a6b",
		"SUSPENSE_ACCOUNT_ID": "1b5f8f1e-6f0e-4b8e-9f4a-2c1d3e4f5a6b", "LEDGER_ADDR": "ledger:9090",
		"TLS_CERT_FILE": "/c", "TLS_KEY_FILE": "/k", "TLS_CA_FILE": "/a", "TRACING_ENDPOINT": "otel:4317"}
	if c, err := loadSuspenseConfig(env(kv), noFile, true); err != nil || c.Tracing.Endpoint != "otel:4317" {
		t.Errorf("set: %+v, %v", c.Tracing, err)
	}
	kv["TRACING_ENDPOINT"] = "http://otel"
	if _, err := loadSuspenseConfig(env(kv), noFile, true); err == nil || !strings.Contains(err.Error(), "TRACING_ENDPOINT") {
		t.Errorf("bad endpoint: %v", err)
	}
}
