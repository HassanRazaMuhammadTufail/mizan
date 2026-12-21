package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

func noFiles(string) ([]byte, error) { return nil, errors.New("no such file") }

var base = map[string]string{ //nolint:gosec // file paths and test ids, not credentials
	"TLS_CERT_FILE": "/c/cards.crt", "TLS_KEY_FILE": "/c/cards.key", "TLS_CA_FILE": "/c/ca.crt",
	"LEDGER_ADDR": "ledger:9090", "OPENBAO_ADDR": "https://openbao:8200", "OPENBAO_TOKEN": "t",
	"CARDS_SETTLEMENT_ACCOUNT_ID": "0193f5a6-0000-7000-8000-000000000001",
	"CARDS_SUSPENSE_ACCOUNT_ID":   "0193f5a6-0000-7000-8000-000000000002",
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
	c, err := loadCardsConfig(env(base), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if c.ISOAddr != ":8583" || c.ChargebackAddr != ":8443" || c.NetworkName != "simulators" || c.LedgerServerName != "ledger" ||
		c.LedgerInsecure || c.AuthValidity != 192*time.Hour || c.ExchangeTimeout != 10*time.Second || c.RecoveryEvery != 30*time.Second {
		t.Errorf("config = %+v", c)
	}
	if c.Transit.PIIKey != tokens.PANKey || c.Transit.IndexKey != tokens.IndexKey || c.Transit.AllowPlaintext {
		t.Errorf("transit = %+v", c.Transit)
	}
}

func TestConfigNeedsTLSPeersAndAccounts(t *testing.T) {
	_, err := loadCardsConfig(env(map[string]string{}), noFiles)
	if err == nil {
		t.Fatal("started without configuration")
	}
	for _, name := range []string{"TLS_CERT_FILE", "TLS_KEY_FILE", "TLS_CA_FILE", "LEDGER_ADDR", "OPENBAO_ADDR", "OPENBAO_TOKEN",
		"CARDS_SETTLEMENT_ACCOUNT_ID", "CARDS_SUSPENSE_ACCOUNT_ID"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
}

func TestConfigRejectsBadValues(t *testing.T) {
	_, err := loadCardsConfig(env(with(map[string]string{"CARDS_SUSPENSE_ACCOUNT_ID": "suspense", "AUTH_VALIDITY": "1m",
		"LOG_LEVEL": "loud", "GRPC_INSECURE_FOR_TESTS": "maybe"})), noFiles)
	if err == nil {
		t.Fatal("accepted bad values")
	}
	for _, name := range []string{"CARDS_SUSPENSE_ACCOUNT_ID", "AUTH_VALIDITY", "LOG_LEVEL", "GRPC_INSECURE_FOR_TESTS"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
}

func TestConfigPublisher(t *testing.T) {
	c, err := loadCardsConfig(env(base), noFiles)
	if err != nil || c.Publisher.enabled() {
		t.Fatalf("default: publishing on (%+v) or %v", c.Publisher, err)
	}
	c, err = loadCardsConfig(env(with(map[string]string{"OUTBOX_DATABASE_URL": "postgres://p@db/cards", "KAFKA_BROKERS": "k:9093",
		"KAFKA_SERVER_NAME": "broker"})), noFiles)
	if err != nil || !c.Publisher.enabled() || c.Publisher.ServerName != "broker" {
		t.Fatalf("publisher = %+v, %v", c.Publisher, err)
	}
	if _, err := loadCardsConfig(env(with(map[string]string{"KAFKA_BROKERS": "k:9093"})), noFiles); err == nil ||
		!strings.Contains(err.Error(), "go together") {
		t.Errorf("brokers alone: %v", err)
	}
}
