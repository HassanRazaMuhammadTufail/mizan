package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

func noFiles(string) ([]byte, error) { return nil, errors.New("no such file") }

var base = map[string]string{ //nolint:gosec // file paths, not credentials
	"TLS_CERT_FILE": "/c/product.crt", "TLS_KEY_FILE": "/c/product.key", "TLS_CA_FILE": "/c/ca.crt",
	"LEDGER_ADDR": "ledger:9090", "PRODUCT_BOOK_FILE": "/etc/mizan/book.json",
}

func TestConfigDefaults(t *testing.T) {
	// 21:30 UTC on 31 Dec is already 1 Jan in Dubai (UTC+4).
	now := time.Date(2026, 12, 31, 21, 30, 0, 0, time.UTC)
	c, err := loadConfig(env(base), noFiles, now)
	if err != nil {
		t.Fatal(err)
	}
	if c.Date.Format(time.DateOnly) != "2027-01-01" || c.Insecure || c.LedgerServerName != "ledger" || c.TLS.Cert != "/c/product.crt" {
		t.Errorf("config = %+v", c)
	}
}

func TestConfigRunDateAndProblems(t *testing.T) {
	kv := map[string]string{"RUN_DATE": "2027-02-28"}
	for k, v := range base {
		kv[k] = v
	}
	c, err := loadConfig(env(kv), noFiles, time.Now())
	if err != nil || c.Date.Format(time.DateOnly) != "2027-02-28" {
		t.Fatalf("date %v err %v", c.Date, err)
	}
	_, err = loadConfig(env(map[string]string{"RUN_DATE": "28/02/2027", "LOG_LEVEL": "loud"}), noFiles, time.Now())
	if err == nil {
		t.Fatal("accepted an empty, invalid configuration")
	}
	for _, name := range []string{"PRODUCT_BOOK_FILE", "LEDGER_ADDR", "TLS_CERT_FILE", "RUN_DATE", "LOG_LEVEL"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
}

func TestInsecureNeedsNoTLS(t *testing.T) {
	c, err := loadConfig(env(map[string]string{"GRPC_INSECURE_FOR_TESTS": "true", "LEDGER_ADDR": "x:1", "PRODUCT_BOOK_FILE": "b"}), noFiles, time.Now())
	if err != nil || !c.Insecure {
		t.Fatalf("c %+v err %v", c, err)
	}
}
