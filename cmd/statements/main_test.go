package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

var golden = filepath.Join("..", "..", "internal", "statements", "testdata", "feb2026.json")

func TestConfig(t *testing.T) {
	_, err := loadConfig(env(nil), func(string) ([]byte, error) { return nil, errors.New("none") })
	if err == nil {
		t.Fatal("loaded with nothing set")
	}
	for _, n := range []string{"LEDGER_ADDR", "TLS_CERT_FILE", "TLS_KEY_FILE", "TLS_CA_FILE"} {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error %q does not name %s", err, n)
		}
	}
	c, err := loadConfig(env(map[string]string{"LEDGER_ADDR": "ledger:9090", "TLS_CERT_FILE": "/c", "TLS_KEY_FILE": "/k", "TLS_CA_FILE": "/a"}), nil)
	if err != nil || c.ServerName != "ledger" || c.Insecure || c.TLS.CA != "/a" {
		t.Errorf("config %+v, %v", c, err)
	}
	c, err = loadConfig(env(map[string]string{"LEDGER_ADDR": "x:1", "GRPC_INSECURE_FOR_TESTS": "true"}), nil)
	if err != nil || !c.Insecure {
		t.Errorf("insecure config %+v, %v", c, err)
	}
}

func TestVerifyCommand(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"verify", golden}, env(nil), &out); err != nil || !strings.HasPrefix(out.String(), "ok: ") {
		t.Fatalf("verify golden: %v %q", err, out.String())
	}
	b, err := os.ReadFile(golden) //nolint:gosec // fixed test path
	if err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	doctored := bytes.Replace(b, []byte(`"credit_minor": 50000`), []byte(`"credit_minor": 90000`), 1)
	if err := os.WriteFile(bad, doctored, 0o600); err != nil { //nolint:gosec // temp dir
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"verify", bad}, env(nil), &out); err == nil {
		t.Fatal("a doctored statement verified")
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"generate", "-format", "pdf"}, {"generate", "-format", "both"}, {"verify"}} {
		if err := run(context.Background(), args, env(nil), &bytes.Buffer{}); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}
