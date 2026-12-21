package recon

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
)

// fakePayments answers like the payments service: every key's payment plus
// a shared one in every chunk (an original asked for in several), paged
// by pageSize.
type fakePayments struct {
	calls, pageSize int
	actors          []string
}

func (f *fakePayments) ListPaymentsForReconciliation(ctx context.Context, in *paymentsv1.ListPaymentsForReconciliationRequest, _ ...grpc.CallOption) (*paymentsv1.ListPaymentsForReconciliationResponse, error) {
	f.calls++
	md, _ := metadata.FromOutgoingContext(ctx)
	f.actors = append(f.actors, md.Get("x-mizan-actor")...)
	if len(in.GetUetrs()) > 500 || len(in.GetPaymentIds()) > 500 {
		return nil, fmt.Errorf("too many keys")
	}
	all := []*paymentsv1.ReconPayment{{Id: "shared", Kind: paymentsv1.PaymentKind_PAYMENT_KIND_OUTBOUND, State: paymentsv1.PaymentState_PAYMENT_STATE_RETURNED}}
	for _, u := range in.GetUetrs() {
		all = append(all, &paymentsv1.ReconPayment{Id: "p-" + u, Uetr: u, Kind: paymentsv1.PaymentKind_PAYMENT_KIND_INBOUND,
			State: paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, Currency: "AED", AmountMinor: 5})
	}
	for _, id := range in.GetPaymentIds() {
		all = append(all, &paymentsv1.ReconPayment{Id: id, Kind: paymentsv1.PaymentKind_PAYMENT_KIND_RETURN, OriginalPaymentId: "shared"})
	}
	start := 0
	if in.GetPageToken() != "" {
		start, _ = strconv.Atoi(in.GetPageToken())
	}
	end := min(start+f.pageSize, len(all))
	out := &paymentsv1.ListPaymentsForReconciliationResponse{Payments: all[start:end]}
	if end < len(all) {
		out.NextPageToken = strconv.Itoa(end)
	}
	return out, nil
}

func TestGRPCPaymentsChunksPagesAndDedups(t *testing.T) {
	var uetrs, ids []string
	for i := range 1203 {
		uetrs = append(uetrs, fmt.Sprintf("u%04d", i))
	}
	for i := range 7 {
		ids = append(ids, fmt.Sprintf("r%d", i))
	}
	f := &fakePayments{pageSize: 100}
	got, err := GRPCPayments{Client: f}.Lookup(context.Background(), uetrs, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1203+7+1 {
		t.Fatalf("got %d payments", len(got))
	}
	seen := map[string]bool{}
	for i, p := range got {
		if seen[p.ID] {
			t.Fatalf("%s twice", p.ID)
		}
		seen[p.ID] = true
		if i > 0 && got[i-1].ID >= p.ID {
			t.Fatal("not in id order")
		}
	}
	// Three chunks of at most 500 UETRs, each read to its last page.
	if f.calls != 6+6+3 {
		t.Errorf("%d calls", f.calls)
	}
	for _, a := range f.actors {
		if a != Actor {
			t.Fatalf("actor %q", a)
		}
	}
	for _, p := range got {
		switch p.ID {
		case "shared":
			if p.Kind != "outbound" || p.State != "returned" {
				t.Errorf("%+v", p)
			}
		case "p-u0000":
			if p.Kind != "inbound" || p.State != "settled" || p.UETR != "u0000" || p.Amount != 5 || p.Currency != "AED" {
				t.Errorf("%+v", p)
			}
		case "r0":
			if p.Kind != "return" || p.OriginalID != "shared" {
				t.Errorf("%+v", p)
			}
		}
	}
	if got, err := (GRPCPayments{Client: f}).Lookup(context.Background(), nil, nil); err != nil || len(got) != 0 {
		t.Fatalf("no keys: %v %v", got, err)
	}
}
