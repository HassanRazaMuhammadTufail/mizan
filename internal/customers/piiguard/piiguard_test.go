package piiguard

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
)

func TestCheckMessageAcceptsIDsAndCodes(t *testing.T) {
	ok := &customersv1.KycRecord{Id: "0198b000-0000-7000-8000-000000000001", CustomerId: "0198b000-0000-7000-8000-000000000002",
		State: customersv1.KycState_KYC_STATE_REJECTED, RejectionReason: "document_expired", SubmittedAt: timestamppb.Now()}
	if err := CheckMessage(ok); err != nil {
		t.Fatal(err)
	}
}

func TestCheckMessageRefusesPersonalData(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		// Even masked forms are refused: events carry ids only.
		"masked name": {CheckMessage(&customersv1.Customer{Id: "c1", FullNameMasked: "M*** A***"}), "full_name_masked"},
		"masked iban": {CheckMessage(&customersv1.CustomerAccount{LedgerAccountId: "a1", IbanMasked: "AE07****3456"}), "iban_masked"},
		"nested":      {CheckMessage(&customersv1.RevealCustomerPiiResponse{Pii: &customersv1.CustomerPii{CustomerId: "c1", Mobile: "+971501234567"}}), "pii"},
		"email value": {CheckMessage(&customersv1.KycRecord{Id: "c1", RejectionReason: "mariam@example.ae"}), "email address"},
		"phone value": {CheckMessage(&customersv1.KycRecord{Id: "+971501234567"}), "phone number"},
		"eid value":   {CheckMessage(&customersv1.KycRecord{Id: "784-1990-1234567-1"}), "Emirates ID"},
		"iban value":  {CheckMessage(&customersv1.KycRecord{Id: "AE070331234567890123456"}), "IBAN"},
		"struct key":  {CheckMessage(mustStruct(t, map[string]any{"customer": map[string]any{"dateOfBirth": "x"}})), "birth"},
	} {
		if tc.err == nil || !strings.Contains(tc.err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error mentioning %q", name, tc.err, tc.want)
		}
	}
}

func TestCheckJSON(t *testing.T) {
	if err := CheckJSON([]byte(`{"event":"customer.activated","customer_id":"c1","tier":"standard","amounts":[1,2]}`)); err != nil {
		t.Fatal(err)
	}
	for payload, want := range map[string]string{
		`{"customer_id":"c1","fullName":"Mariam"}`:           "name",
		`{"customer":{"contact":{"email_address":"x"}}}`:     "email",
		`{"customer_id":"c1","note":"call +971501234567"}`:   "phone number",
		`{"items":[{"ref":"784199012345671"}]}`:              "Emirates ID",
		`not json`:                                           "not JSON",
		`{"accounts":[{"id":"a1","payeeIban":"AE07"}]}`:      "iban",
		`{"customer_id":"c1","x":"AE070331234567890123456"}`: "IBAN",
	} {
		err := CheckJSON([]byte(payload))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", payload, err, want)
		}
	}
}

func TestWords(t *testing.T) {
	for in, want := range map[string]string{
		"full_name_masked": "full name masked", "dateOfBirth": "date of birth", "customer-id": "customer id",
		"IBAN": "iban", "ledgerAccountID": "ledger account id",
	} {
		if got := strings.Join(words(in), " "); got != want {
			t.Errorf("words(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLeaks(t *testing.T) {
	if got := Leaks("customer MARIAM created", "Mariam", "", "Omar"); len(got) != 1 || got[0] != "Mariam" {
		t.Fatalf("Leaks = %v", got)
	}
}

func mustStruct(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
