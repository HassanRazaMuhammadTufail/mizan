package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

// spanText is everything a span could show a person reading the trace
// viewer: name, attributes, events, links, status and resource.
func spanText(t *testing.T, spans tracetest.SpanStubs) string {
	t.Helper()
	var b strings.Builder
	for _, s := range spans {
		j, err := json.Marshal(struct {
			Name   string
			Attrs  any
			Events any
			Links  any
			Status any
			Res    any
		}{s.Name, s.Attributes, s.Events, s.Links, s.Status, s.Resource.Attributes()})
		if err != nil {
			t.Fatal(err)
		}
		b.Write(j)
		b.WriteByte('\n')
	}
	return b.String()
}

// TestNoPersonalDataInPaymentsSpans: traced AddPayee, CreateOutboundPayment
// (through the ledger, customers and rail) and GetPayment export spans that
// hold none of the payee's name, IBANs, BIC, or the payer's reference
// (ADR-007), and the spans are the ones that were meant to be there: the
// payments server spans, the ledger and customers client spans, and the rail
// call's client span.
func TestNoPersonalDataInPaymentsSpans(t *testing.T) {
	tp, exp := oteltest.New("payments")
	e := newOutboundEnvTraced(t, tp)
	cid, acct := e.customer(t, true, 1000_00)

	ib := e.payeeIBAN(t)
	printed := ib[:4] + " " + ib[4:8] + " " + ib[8:]
	added, err := e.client.AddPayee(asCustomer(cid), addReq("trace-payee", cid, printed, payeeName))
	if err != nil {
		t.Fatal(err)
	}
	pid := uuid.MustParse(added.GetPayee().GetId())
	out, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("trace-out", cid, acct, pid, 25_00))
	if err != nil {
		t.Fatal(err)
	}
	settled := e.waitState(t, out.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
	if _, err := e.client.GetPayment(asCustomer(cid), &paymentsv1.GetPaymentRequest{PaymentId: out.GetPayment().GetId()}); err != nil {
		t.Fatal(err)
	}
	e.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear) // a second payee: its name is the same constant

	time.Sleep(200 * time.Millisecond) // server spans end just after the reply
	spans := exp.GetSpans()
	var server, ledgerCall, customersCall, railCall bool
	for _, s := range spans {
		switch {
		case s.SpanKind == trace.SpanKindServer && s.Name == "mizan.payments.v1.PaymentService/CreateOutboundPayment":
			server = true
		case s.SpanKind == trace.SpanKindClient && strings.HasPrefix(s.Name, "mizan.ledger.v1.LedgerService/"):
			ledgerCall = true
		case s.SpanKind == trace.SpanKindClient && strings.HasPrefix(s.Name, "mizan.customers.v1.CustomerService/"):
			customersCall = true
		case s.SpanKind == trace.SpanKindClient && s.Name == "POST":
			railCall = true
		}
		for _, a := range s.Attributes {
			if !otel.AllowedAttributes[a.Key] {
				t.Errorf("%s: attribute %s is not allow-listed", s.Name, a.Key)
			}
		}
	}
	if !server || !ledgerCall || !customersCall || !railCall {
		names := make([]string, len(spans))
		for i, s := range spans {
			names[i] = fmt.Sprintf("%s/%s", s.SpanKind, s.Name)
		}
		t.Fatalf("server %v ledger %v customers %v rail %v; spans: %v", server, ledgerCall, customersCall, railCall, names)
	}

	text := spanText(t, spans)
	for what, needle := range map[string]string{
		"payee name":           payeeName,
		"payee surname":        "Payeename",
		"payee IBAN":           ib,
		"payee IBAN (printed)": printed,
		"payee BIC":            otherBIC,
		"remittance text":      outRef,
		"reference":            "Invoice 4471",
		"payee id key":         "trace-payee",
		"UETR":                 settled.GetUetr(),
	} {
		if needle != "" && strings.Contains(text, needle) {
			t.Errorf("an exported span contains the %s %q", what, needle)
		}
	}
}
