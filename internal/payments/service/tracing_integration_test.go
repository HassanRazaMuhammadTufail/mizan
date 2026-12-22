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
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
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
// (through the ledger, customers and rail), GetPayment and an inbound payment
// (whose account customers looks up by IBAN) export spans that hold none of
// the payee's or payer's name, IBANs, BIC, or the payer's reference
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

	creditor := e.ibanOf(t, acct)
	in := e.inbound(t, creditor, clearSender, 30_00)
	e.sendViaRail(t, in)
	e.waitUETR(t, in.UETR, store.StateSettled)

	time.Sleep(200 * time.Millisecond) // server spans end just after the reply
	spans := exp.GetSpans()
	var server, ledgerCall, customersCall, lookupCall, railCall bool
	for _, s := range spans {
		switch {
		case s.SpanKind == trace.SpanKindServer && s.Name == "mizan.payments.v1.PaymentService/CreateOutboundPayment":
			server = true
		case s.SpanKind == trace.SpanKindClient && strings.HasPrefix(s.Name, "mizan.ledger.v1.LedgerService/"):
			ledgerCall = true
		case s.SpanKind == trace.SpanKindClient && s.Name == "mizan.customers.v1.CustomerService/ResolveAccount":
			lookupCall = true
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
	if !server || !ledgerCall || !customersCall || !lookupCall || !railCall {
		names := make([]string, len(spans))
		for i, s := range spans {
			names[i] = fmt.Sprintf("%s/%s", s.SpanKind, s.Name)
		}
		t.Fatalf("server %v ledger %v customers %v lookup %v rail %v; spans: %v", server, ledgerCall, customersCall, lookupCall, railCall, names)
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
		"creditor IBAN":        creditor,
		"payer IBAN":           in.Debtor.IBAN,
		"payer name":           clearSender,
		"payer reference":      inRef,
	} {
		if needle != "" && strings.Contains(text, needle) {
			t.Errorf("an exported span contains the %s %q", what, needle)
		}
	}
}

// TestOutboundPaymentIsOneTrace: an outbound payment is one trace through
// payments and the rail and back, over both HTTP hops: the payments server
// span, the POST to the rail, the rail's server span, the rail's callback, the
// payments callback's server span, and under that the ledger call that settles
// the hold. The settled event is written under the callback's span, so its
// trace (Kafka, AML) is this one too. The rail delays the pacs.002, so it comes
// after the gRPC call has returned.
func TestOutboundPaymentIsOneTrace(t *testing.T) {
	tp, exp := oteltest.New("payments")
	e := newOutboundEnvTraced(t, tp)
	if _, err := e.rail.rail.AddRule(rail.Rule{Mode: rail.ModeLateACSC, Delay: rail.Duration(700 * time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	cid, acct := e.customer(t, true, 1000_00)
	pid := e.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
	out, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("one-trace", cid, acct, pid, 25_00))
	if err != nil {
		t.Fatal(err)
	}
	returned := time.Now()
	e.waitState(t, out.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)

	const create = "mizan.payments.v1.PaymentService/CreateOutboundPayment"
	var chain []tracetest.SpanStub
	var under map[trace.SpanID][]tracetest.SpanStub
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && len(chain) < 5; time.Sleep(20 * time.Millisecond) {
		under = map[trace.SpanID][]tracetest.SpanStub{}
		var top tracetest.SpanStub
		for _, s := range exp.GetSpans() {
			under[s.Parent.SpanID()] = append(under[s.Parent.SpanID()], s)
			if s.Name == create && s.SpanKind == trace.SpanKindServer {
				top = s
			}
		}
		if !top.SpanContext.IsValid() {
			continue
		}
		chain = []tracetest.SpanStub{top}
		for _, want := range []struct {
			name string
			kind trace.SpanKind
		}{{"POST", trace.SpanKindClient}, {"POST /v1/pacs008", trace.SpanKindServer}, {"POST", trace.SpanKindClient}, {"POST /", trace.SpanKindServer}} {
			for _, s := range under[chain[len(chain)-1].SpanContext.SpanID()] {
				if s.Name == want.name && s.SpanKind == want.kind {
					chain = append(chain, s)
					break
				}
			}
		}
	}
	if len(chain) != 5 {
		names := make([]string, len(chain))
		for i, s := range chain {
			names[i] = s.Name
		}
		t.Fatalf("the parent chain stops after %v", names)
	}
	for _, s := range chain {
		if s.SpanContext.TraceID() != chain[0].SpanContext.TraceID() {
			t.Errorf("%s is in another trace", s.Name)
		}
	}
	callback := chain[4]
	if !callback.StartTime.After(returned) {
		t.Error("the callback did not come after the call returned: the test shows nothing about a late one")
	}
	settled := false
	for _, s := range under[callback.SpanContext.SpanID()] {
		settled = settled || (s.SpanKind == trace.SpanKindClient && strings.HasPrefix(s.Name, "mizan.ledger.v1.LedgerService/"))
	}
	if !settled {
		t.Error("no ledger call under the callback's span")
	}
	var stored string
	if err := e.pdb.Super.QueryRow(t.Context(), `SELECT traceparent FROM payments.outbox WHERE aggregate_id = $1`,
		out.GetPayment().GetId()).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := callback.SpanContext.TraceID().String() + "-" + callback.SpanContext.SpanID().String(); !strings.Contains(stored, want) {
		t.Errorf("the settled event's traceparent %q is not the callback's span %s", stored, want)
	}
}
