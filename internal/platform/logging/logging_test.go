package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestSensitiveValuesAreMasked(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "ledger", slog.LevelInfo)

	log.Info("payment created",
		slog.String("payment_id", "pay_123"),
		slog.String("iban", "AE070331234567890123456"),
		slog.String("Emirates-ID", "784-1990-1234567-1"),
		slog.Group("payee", slog.String("name", "Omar"), slog.String("IBAN", "AE460260001015333439101")),
		slog.Group("card", slog.Int64("pan", 4111111111111111)),
	)

	out := buf.String()
	for _, leaked := range []string{"AE070331234567890123456", "784-1990-1234567-1", "AE460260001015333439101", "4111111111111111"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("log line leaks %q: %s", leaked, out)
		}
	}

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("log line is not JSON: %v", err)
	}
	if rec["service"] != "ledger" || rec["payment_id"] != "pay_123" {
		t.Fatalf("non-sensitive fields lost: %s", out)
	}
	if payee, _ := rec["payee"].(map[string]any); payee["name"] != "Omar" || payee["IBAN"] != Masked {
		t.Fatalf("group not masked correctly: %s", out)
	}
}

func TestIsSensitive(t *testing.T) {
	cases := map[string]bool{
		"password": true, "API_KEY": true, "card-number": true, "Phone": true,
		"Mobile": true, "full_name": true, "msisdn": true,
		"payment_id": false, "amount_minor": false, "currency": false, "status": false,
	}
	for key, want := range cases {
		if got := IsSensitive(key); got != want {
			t.Errorf("IsSensitive(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestCaptureFindsLeaks(t *testing.T) {
	log, c := NewCapture("customers")
	log.Info("customer created", slog.String("customer_id", "c-1"), slog.String("mobile", "+971501234567"),
		slog.String("note", "Mariam called"))
	if got := c.Leaks("+971501234567", "mariam", "", "Omar"); len(got) != 1 || got[0] != "mariam" {
		t.Fatalf("Leaks = %v; want only the unmasked name", got)
	}
	if !strings.Contains(c.String(), `"service":"customers"`) || !strings.Contains(c.String(), Masked) {
		t.Fatalf("capture is not the production logger: %s", c.String())
	}
}
