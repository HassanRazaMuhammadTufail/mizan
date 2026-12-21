package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

func noFile(string) ([]byte, error) { return nil, errors.New("no file") }

const validIBAN = "AE070331234567890123456"

func full() map[string]string {
	return map[string]string{"RECON_DATABASE_URL": "postgres://r", "PAYMENTS_DATABASE_URL": "postgres://p",
		"LEDGER_ADDR": "ledger:9090", "TLS_CERT_FILE": "/c", "TLS_KEY_FILE": "/k", "TLS_CA_FILE": "/a",
		"RAIL_URL": "https://rail:8443", "RAIL_TLS_CERT_FILE": "/rc", "RAIL_TLS_KEY_FILE": "/rk", "RAIL_TLS_CA_FILE": "/ra",
		"RAIL_STATEMENT_ACCOUNTS": " " + validIBAN + " ,", "RAIL_SETTLEMENT_ACCOUNT_ID": "0b5f8f1e-6f0e-4b8e-9f4a-2c1d3e4f5a6b"}
}

func TestConfig(t *testing.T) {
	_, err := loadConfig(env(nil), noFile, true)
	if err == nil {
		t.Fatal("loaded with nothing set")
	}
	for _, n := range []string{"RECON_DATABASE_URL", "PAYMENTS_DATABASE_URL", "LEDGER_ADDR", "RAIL_URL",
		"RAIL_SETTLEMENT_ACCOUNT_ID", "RAIL_TLS_CERT_FILE", "TLS_CERT_FILE"} {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error %q does not name %s", err, n)
		}
	}
	c, err := loadConfig(env(full()), noFile, true)
	if err != nil || len(c.Accounts) != 1 || c.Accounts[0] != validIBAN || c.LedgerServer != "ledger" || c.RailServer != "simulators" {
		t.Fatalf("%+v %v", c, err)
	}
	// Without accounts recon reads the participant-wide statement (AED).
	wide := full()
	delete(wide, "RAIL_STATEMENT_ACCOUNTS")
	if c, err := loadConfig(env(wide), noFile, true); err != nil || len(c.Accounts) != 0 || c.StatementCurrency != "AED" {
		t.Fatalf("participant-wide config %+v %v", c, err)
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
