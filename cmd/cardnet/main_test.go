package main

import (
	"os"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := m[p]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
}

func with(extra map[string]string) map[string]string {
	m := map[string]string{
		"TLS_CERT_FILE": "c", "TLS_KEY_FILE": "k", "TLS_CA_FILE": "ca",
		"CARDNET_ISSUER_ADDR": "cards:9583", "CARDNET_NOTIFY_URL": "https://cards:8443",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

const cards = `[{"token":"tok_test_1","pan":"4000001234567899","expiry":"2912"}]`

func TestLoadConfig(t *testing.T) {
	fs := files(map[string]string{"c.json": cards})
	c, err := loadConfig([]string{"--seed", "42"}, env(with(map[string]string{"CARDNET_CARDS_FILE": "c.json", "CARDNET_REVERSE_ON_TIMEOUT": "true"})), fs)
	if err != nil {
		t.Fatal(err)
	}
	if c.Net.Seed != 42 || len(c.Cards) != 1 || c.ControlAddr != "127.0.0.1:8082" || !c.Net.ReverseOnTimeout ||
		c.Net.IssuerName != "cards" || c.Net.ValidityDays != 7 {
		t.Fatalf("config = %+v", c)
	}
}

func TestLoadConfigRefusals(t *testing.T) {
	fs := files(map[string]string{"bad.json": "{"})
	tests := []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"bad cards file", with(map[string]string{"CARDNET_CARDS_FILE": "bad.json"}), nil, "JSON array"},
		{"missing cards file", with(map[string]string{"CARDNET_CARDS_FILE": "nope.json"}), nil, "unreadable"},
		{"public control port", with(map[string]string{"CONTROL_ADDR": "0.0.0.0:8082"}), nil, "loopback"},
		{"hostname control", with(map[string]string{"CONTROL_ADDR": "example.com:8082"}), nil, "loopback"},
		{"bad seed", with(nil), []string{"--seed", "x"}, "seed"},
		{"bad date", with(map[string]string{"CARDNET_BUSINESS_DATE": "yesterday"}), nil, "CARDNET_BUSINESS_DATE"},
		{"bad validity", with(map[string]string{"CARDNET_VALIDITY_DAYS": "0"}), nil, "CARDNET_VALIDITY_DAYS"},
		{"no issuer", map[string]string{"TLS_CERT_FILE": "c", "TLS_KEY_FILE": "k", "TLS_CA_FILE": "ca", "CARDNET_NOTIFY_URL": "https://x"}, nil, "CARDNET_ISSUER_ADDR"},
		{"no tls", map[string]string{"CARDNET_ISSUER_ADDR": "a:1", "CARDNET_NOTIFY_URL": "https://x"}, nil, "TLS_CERT_FILE"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(tc.args, env(tc.env), fs)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}
