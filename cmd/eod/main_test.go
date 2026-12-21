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

func TestConfig(t *testing.T) {
	_, err := loadConfig(env(nil), noFile, true)
	if err == nil {
		t.Fatal("loaded with nothing set")
	}
	for _, n := range []string{"EOD_DATABASE_URL", "LEDGER_DATABASE_URL", "LEDGER_ADDR", "TLS_CERT_FILE"} {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error %q does not name %s", err, n)
		}
	}
	// The operator commands need only the run log.
	c, err := loadConfig(env(map[string]string{"EOD_DATABASE_URL": "postgres://x"}), noFile, false)
	if err != nil || c.EODURL != "postgres://x" {
		t.Errorf("operator config %+v %v", c, err)
	}
	c, err = loadConfig(env(map[string]string{"EOD_DATABASE_URL_FILE": "/run/secrets/eod", "LEDGER_DATABASE_URL": "postgres://l",
		"LEDGER_ADDR": "ledger:9090", "TLS_CERT_FILE": "/c", "TLS_KEY_FILE": "/k", "TLS_CA_FILE": "/a"}),
		func(string) ([]byte, error) { return []byte("postgres://from-file\n"), nil }, true)
	if err != nil || c.EODURL != "postgres://from-file" || c.LedgerServer != "ledger" {
		t.Errorf("run config %+v %v", c, err)
	}
}

func TestParseOverride(t *testing.T) {
	o, err := parseOverride("mark-done", []string{"-date", "2026-02-28", "-step", "reconcile", "-actor", "user:ops-1", "-reason", "done by hand"})
	if err != nil || o.step != "reconcile" || o.actor != "user:ops-1" || o.date.Format("2006-01-02") != "2026-02-28" {
		t.Errorf("%+v %v", o, err)
	}
	for _, args := range [][]string{
		{"-date", "2026-02-30", "-step", "a", "-actor", "user:x", "-reason", "r"},
		{"-date", "2026-02-28", "-actor", "user:x", "-reason", "r"},
		{"-date", "2026-02-28", "-step", "a", "-actor", "user:x"},
	} {
		if _, err := parseOverride("rerun", args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"run", "-date", "tomorrow"}, {"status"}, {"rerun", "-date", "2026-01-01"}} {
		if err := run(context.Background(), args, env(nil), noFile, &bytes.Buffer{}); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}
