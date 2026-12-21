package railclient

import (
	"bytes"
	"crypto/tls"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
)

func TestClassify(t *testing.T) {
	for code, want := range map[int]Outcome{
		202: Accepted, 400: Refused, 403: Refused, 413: Refused, 422: Refused,
		409: Unknown, 408: Unknown, 429: Unknown, 500: Unknown, 503: Unknown, 504: Unknown, 200: Unknown,
	} {
		if got, _ := Classify(code); got != want {
			t.Errorf("HTTP %d: %s, want %s", code, got, want)
		}
	}
}

// Every attempt of a payment must be the same message, or the rail would
// refuse a resubmission as a different transfer.
func TestPacs008IsTheSameOnEveryAttempt(t *testing.T) {
	tr := Transfer{
		PaymentID: uuid.MustParse("01890a5d-ac96-774b-bcce-b302099a8057"),
		CreatedAt: time.Date(2026, 12, 21, 9, 30, 15, 123456789, time.UTC),
		UETR:      "5b6b1c2e-3f4a-4b5c-9d6e-7f8091a2b3c4", EndToEndID: "01890a5dac96774bbcceb302099a8057",
		Amount:   iso20022.Amount{Minor: 250_00, Currency: "AED"},
		Debtor:   Party{Name: "Mizan Bank", IBAN: "AE070331234567890123456", AgentBIC: "MIZNAEA0XXX"},
		Creditor: Party{Name: "Omar Sample", IBAN: "AE070331234567890123456", AgentBIC: "FKRLAEA0XXX"},
	}
	a, err := Pacs008(tr)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Pacs008(tr)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatal("two builds differ")
	}
	ct, err := iso20022.ParseCreditTransfer(a)
	if err != nil || ct.UETR != tr.UETR || ct.MessageID != MessageID(tr.PaymentID) || len(ct.MessageID) > 35 {
		t.Fatalf("%+v %v", ct, err)
	}
}

func TestNewRefusesPlaintext(t *testing.T) {
	if _, err := New("http://rail:8443", &tls.Config{MinVersion: tls.VersionTLS13}, time.Second); err == nil {
		t.Fatal("http accepted")
	}
	if _, err := New("https://rail:8443", nil, time.Second); err == nil {
		t.Fatal("no TLS accepted")
	}
}
