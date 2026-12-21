package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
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

// baseRun is a run configuration without reconciliation.
func baseRun() map[string]string {
	return map[string]string{"EOD_DATABASE_URL": "postgres://e", "LEDGER_DATABASE_URL": "postgres://l",
		"LEDGER_ADDR": "ledger:9090", "TLS_CERT_FILE": "/c", "TLS_KEY_FILE": "/k", "TLS_CA_FILE": "/a"}
}

const (
	settleID  = "0b8f5c1e-3a4d-4c55-9a5e-0d1f6f1d2a10"
	suspendID = "6a0e7d0c-5b8a-4f0e-8e7e-3c2b1a0f9e21"
	ibanOK    = "AE070331234567890123456"
)

func withRecon(kv map[string]string) map[string]string {
	for k, v := range map[string]string{"RECON_DATABASE_URL": "postgres://r", "PAYMENTS_ADDR": "payments:9090",
		"RECON_TLS_CERT_FILE": "/rc", "RECON_TLS_KEY_FILE": "/rk", "RAIL_URL": "https://rail:8443",
		"RAIL_TLS_CERT_FILE": "/c2", "RAIL_TLS_KEY_FILE": "/k2", "RAIL_TLS_CA_FILE": "/a2",
		"RAIL_STATEMENT_ACCOUNTS": "AE07 0331 2345 6789 0123 456, " + ibanOK, "RAIL_SETTLEMENT_ACCOUNT_ID": settleID,
		"SUSPENSE_ACCOUNT_ID": suspendID} {
		kv[k] = v
	}
	return kv
}

func TestReconConfigAbsent(t *testing.T) {
	c, err := loadConfig(env(baseRun()), noFile, true)
	if err != nil || c.Recon != nil {
		t.Fatalf("without RECON_* config: %+v %v", c.Recon, err)
	}
	// The step is not a silent pass: it is NOT BUILT and says why.
	out, err := reconOff{}.Reconcile(context.Background(), time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC))
	if err != nil || !eod.IsNotBuilt(out) || !strings.Contains(out, "not configured") || !strings.Contains(out, "2026-04-10") {
		t.Errorf("outcome %q %v", out, err)
	}
	// In the plan, the reconcile step reports it, and the report lists it.
	d := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	for _, s := range (eod.Config{Ledger: nopView{}, Reconciler: reconOff{}}).Plan(d) {
		if s.Name != eod.StepReconcile {
			continue
		}
		out, err := s.Run(context.Background(), eod.Input{Date: d})
		if err != nil || !strings.Contains(out, "not configured") {
			t.Errorf("plan step %q %v", out, err)
		}
	}
}

func TestReconConfigPresent(t *testing.T) {
	c, err := loadConfig(env(withRecon(baseRun())), noFile, true)
	if err != nil || c.Recon == nil {
		t.Fatalf("%v", err)
	}
	r := c.Recon
	if r.ReconURL != "postgres://r" || r.PaymentsAddr != "payments:9090" || r.PaymentsServer != "payments" || r.LedgerTLS.Cert != "/rc" || r.LedgerTLS.CA != "/a" ||
		r.RailServer != "simulators" || r.Currency != "AED" || len(r.Accounts) != 2 || r.Accounts[0] != ibanOK ||
		r.SettlementAccountID != settleID || r.SuspenseAccountID != suspendID || r.StatementCurrency != "AED" {
		t.Errorf("%+v", r)
	}

	// No account list: the rail's participant-wide camt.053, as `recon run`
	// reads it, which covers every customer IBAN (#141).
	kv0 := withRecon(baseRun())
	delete(kv0, "RAIL_STATEMENT_ACCOUNTS")
	kv0["RAIL_STATEMENT_CURRENCY"] = "USD"
	c, err = loadConfig(env(kv0), noFile, true)
	if err != nil || c.Recon == nil || len(c.Recon.Accounts) != 0 || c.Recon.StatementCurrency != "USD" {
		t.Errorf("participant-wide: %+v %v", c.Recon, err)
	}

	// The _FILE form of the database URL also turns it on.
	kv := withRecon(baseRun())
	delete(kv, "RECON_DATABASE_URL")
	kv["RECON_DATABASE_URL_FILE"] = "/run/secrets/recon"
	c, err = loadConfig(env(kv), func(string) ([]byte, error) { return []byte("postgres://rf\n"), nil }, true)
	if err != nil || c.Recon == nil || c.Recon.ReconURL != "postgres://rf" {
		t.Errorf("file: %+v %v", c.Recon, err)
	}

	// Half configured is an error naming what is missing, not a quieter run.
	_, err = loadConfig(env(map[string]string{"RECON_DATABASE_URL": "postgres://r", "EOD_DATABASE_URL": "postgres://e",
		"LEDGER_DATABASE_URL": "postgres://l", "LEDGER_ADDR": "ledger:9090", "TLS_CERT_FILE": "/c", "TLS_KEY_FILE": "/k", "TLS_CA_FILE": "/a"}), noFile, true)
	for _, n := range []string{"PAYMENTS_ADDR", "RECON_TLS_CERT_FILE", "RAIL_URL",
		"RAIL_SETTLEMENT_ACCOUNT_ID", "SUSPENSE_ACCOUNT_ID"} {
		if err == nil || !strings.Contains(err.Error(), n) {
			t.Errorf("error %v does not name %s", err, n)
		}
	}

	for name, change := range map[string]map[string]string{
		"bad iban":               {"RAIL_STATEMENT_ACCOUNTS": "AE07033123456789012345X"},
		"bad suspense":           {"SUSPENSE_ACCOUNT_ID": "suspense:recon:AED"},
		"same account":           {"SUSPENSE_ACCOUNT_ID": settleID},
		"bad currency":           {"SUSPENSE_CURRENCY": "aed"},
		"bad statement currency": {"RAIL_STATEMENT_CURRENCY": "dirham"},
		"bad settlement":         {"RAIL_SETTLEMENT_ACCOUNT_ID": "x"},
	} {
		kv := withRecon(baseRun())
		for k, v := range change {
			kv[k] = v
		}
		_, err := loadConfig(env(kv), noFile, true)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "AE07033123456789012345X") {
			t.Errorf("%s: the error echoes the IBAN: %v", name, err)
		}
	}
	// The operator commands never need it.
	if c, err := loadConfig(env(map[string]string{"EOD_DATABASE_URL": "postgres://x", "RECON_DATABASE_URL": "postgres://r"}), noFile, false); err != nil || c.Recon != nil {
		t.Errorf("operator config %+v %v", c.Recon, err)
	}
}

func TestNewReconciler(t *testing.T) {
	r := newReconciler(reconParts{SettlementAccountID: settleID, SuspenseAccountID: suspendID, Currency: "AED"})
	if r.SettlementAccountID != settleID || r.Suspense == nil || r.Suspense.SettlementAccountID != settleID ||
		r.Suspense.SuspenseAccountID != suspendID || r.Suspense.Currency != "AED" {
		t.Errorf("%+v %+v", r, r.Suspense)
	}
	if g, ok := r.Ledger.(recon.GRPCLedger); !ok || g.SettlementAccountID != settleID {
		t.Errorf("ledger source %+v", r.Ledger)
	}
}

// nopView is a ledger view that is never read by the reconcile step.
type nopView struct{ eod.LedgerView }

// Reconciliation reads payments over the API; a payments database URL left
// over from the database read is refused, not silently ignored.
func TestReconConfigRefusesPaymentsDatabase(t *testing.T) {
	for _, k := range []string{"PAYMENTS_DATABASE_URL", "PAYMENTS_DATABASE_URL_FILE"} {
		kv := withRecon(baseRun())
		kv[k] = "postgres://p"
		if _, err := loadConfig(env(kv), noFile, true); err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("%s set: err %v", k, err)
		}
	}
}
