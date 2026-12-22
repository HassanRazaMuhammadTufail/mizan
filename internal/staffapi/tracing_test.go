package staffapi_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	staffv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/staff/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

// A staff call is one trace: the staff API's server span and, under it, a
// client span for each backend call and the backend's server span. The staff
// API is behind Kong, so that trace is its own: it links to the caller's
// traceparent and does not join it. No span holds the person's token or
// subject, the reason or the customer's masked name.
func TestStaffCallIsOneTraceWithoutPersonalData(t *testing.T) {
	tp, exp := oteltest.New("staffapi")
	e := newEnvTraced(t, tp)
	sub := "0198b000-0000-7000-8000-00000000abcd"
	token := mint(t, claims(sub, "supervisor"))
	outer, root := tp.TracerProvider().Tracer("test").Start(withToken(token, "user:"+sub), "outside caller")
	calls := map[string]string{ // staff RPC -> backend RPC
		staffv1.StaffService_GetCustomer_FullMethodName:  "mizan.customers.v1.CustomerService/GetCustomer",
		staffv1.StaffService_ListPayments_FullMethodName: "mizan.payments.v1.PaymentService/ListPayments",
		staffv1.StaffService_GetAccount_FullMethodName:   "mizan.ledger.v1.LedgerService/GetAccount",
		staffv1.StaffService_ListAlerts_FullMethodName:   "mizan.aml.v1.AmlService/ListAlerts",
	}
	for m := range calls {
		if err := rpcs[m](outer, e.kong); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
	// A call refused by the guard is traced too.
	if err := rpcs[staffv1.StaffService_GetCustomer_FullMethodName](withToken("not-a-token", ""), e.kong); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("bad token: %v", err)
	}
	root.End()

	find := func(name string, kind trace.SpanKind, parent trace.SpanID) (out tracetest.SpanStub) {
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			for _, s := range exp.GetSpans() {
				if s.Name == name && s.SpanKind == kind && s.Parent.SpanID() == parent {
					return s
				}
			}
		}
		t.Fatalf("no %s span %s under %s", kind, name, parent)
		return
	}
	for m, backend := range calls {
		var server tracetest.SpanStub
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !server.SpanContext.IsValid(); time.Sleep(5 * time.Millisecond) {
			for _, s := range exp.GetSpans() {
				if "/"+s.Name == m && s.SpanKind == trace.SpanKindServer && len(s.Links) == 1 &&
					s.Links[0].SpanContext.TraceID() == root.SpanContext().TraceID() {
					server = s
				}
			}
		}
		if !server.SpanContext.IsValid() {
			t.Fatalf("%s: no server span that links to the caller", m)
		}
		if server.Parent.IsValid() || server.SpanContext.TraceID() == root.SpanContext().TraceID() {
			t.Errorf("%s: the server joined a trace chosen by the caller", m)
		}
		cli := find(backend, trace.SpanKindClient, server.SpanContext.SpanID())
		srv := find(backend, trace.SpanKindServer, cli.SpanContext.SpanID())
		if cli.SpanContext.TraceID() != server.SpanContext.TraceID() || srv.SpanContext.TraceID() != server.SpanContext.TraceID() {
			t.Errorf("%s: the backend call is in another trace", m)
		}
	}

	var text strings.Builder
	for _, s := range exp.GetSpans() {
		j, err := json.Marshal([]any{s.Name, s.Attributes, s.Events, s.Links, s.Status})
		if err != nil {
			t.Fatal(err)
		}
		text.Write(j)
		for _, a := range s.Attributes {
			if !otel.AllowedAttributes[a.Key] {
				t.Errorf("%s: attribute %s is not allow-listed", s.Name, a.Key)
			}
		}
	}
	for what, v := range map[string]string{"token": token, "subject": sub, "bad token": "not-a-token", "customer id": "cust-1",
		"masked name": "M*** A***", "bearer": "Bearer"} {
		if strings.Contains(text.String(), v) {
			t.Errorf("a span holds the %s", what)
		}
	}
}
