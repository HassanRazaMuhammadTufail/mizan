package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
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
	_, _, err = setup(c, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	gs, conns, err := setup(c, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
