package product

import (
	"testing"

	"github.com/google/uuid"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/contractevents"
)

// TestContractEventsKeepInStep ties contractevents to the keys and codes
// the engine really posts with: if a key format, a product code or a
// transaction code changes here, the ledger would stop publishing the
// contract event, and this fails.
func TestContractEventsKeepInStep(t *testing.T) {
	c := uuid.MustParse("01890a5d-ac96-774b-bcce-b302099a8057")
	if contractevents.WakalaCode != WakalaCode || contractevents.MurabahaCode != MurabahaCode ||
		contractevents.CodeProfitAccrual != txnProfitAccrual || contractevents.CodeProfitRelease != txnMurabahaProfitRelease {
		t.Fatal("contractevents constants differ from the engine's")
	}
	for _, tc := range []struct {
		code, key string
		kind      contractevents.Kind
		accrual   eventsv1.AccrualKind
		period    string
	}{
		{txnProfitAccrual, key(WakalaCode, c, "accrual:2027-01-05"), contractevents.Accrual, eventsv1.AccrualKind_ACCRUAL_KIND_DAILY, "2027-01-05"},
		{txnProfitAccrual, key(WakalaCode, c, "true_up:2027-01"), contractevents.Accrual, eventsv1.AccrualKind_ACCRUAL_KIND_TRUE_UP, "2027-01"},
		{txnProfitAccrual, key(WakalaCode, c, "payout:2027-01"), contractevents.Distribution, 0, "2027-01"},
		{txnMurabahaProfitRelease, key(MurabahaCode, c, "release", "3"), contractevents.Accrual, eventsv1.AccrualKind_ACCRUAL_KIND_PROFIT_RELEASE, "3"},
		{txnMurabahaProfitRelease, key(MurabahaCode, c, "release", "settlement"), contractevents.Accrual, eventsv1.AccrualKind_ACCRUAL_KIND_PROFIT_RELEASE, "settlement"},
		// Not contract events.
		{txnWakalaClosure, key(WakalaCode, c, "closure"), contractevents.None, 0, ""},
		{txnMurabahaInstalment, key(MurabahaCode, c, "instalment", "2027-01"), contractevents.None, 0, ""},
		{txnMurabahaSale, key(MurabahaCode, c, "sale"), contractevents.None, 0, ""},
	} {
		m := contractevents.Classify(contractevents.Posting{Service: "product", Code: tc.code, IdempotencyKey: tc.key, ExternalRef: c.String()})
		if m.Kind != tc.kind {
			t.Errorf("%s %s: kind %d, want %d", tc.code, tc.key, m.Kind, tc.kind)
			continue
		}
		if m.Kind == contractevents.None {
			continue
		}
		if m.ContractID != c || m.Accrual != tc.accrual || m.Period != tc.period {
			t.Errorf("%s %s: got %+v", tc.code, tc.key, m)
		}
	}
	// Another service, or a key naming another contract than the external
	// reference, is never a contract event.
	k := key(WakalaCode, c, "accrual:2027-01-05")
	if contractevents.Classify(contractevents.Posting{Service: "payments", Code: txnProfitAccrual, IdempotencyKey: k, ExternalRef: c.String()}).Kind != contractevents.None ||
		contractevents.Classify(contractevents.Posting{Service: "product", Code: txnProfitAccrual, IdempotencyKey: k, ExternalRef: uuid.NewString()}).Kind != contractevents.None {
		t.Error("classified a posting that is not the product engine's")
	}
}
