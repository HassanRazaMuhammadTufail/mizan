package recon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

type closedLedger struct {
	ledgerv1.UnimplementedLedgerServiceServer
}

func (closedLedger) GetBusinessDay(_ context.Context, in *ledgerv1.GetBusinessDayRequest) (*ledgerv1.BusinessDay, error) {
	return &ledgerv1.BusinessDay{BusinessDate: &date.Date{Year: in.GetBusinessDate().GetYear()},
		Status: ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_CLOSED}, nil
}
func (closedLedger) GetAccount(_ context.Context, in *ledgerv1.GetAccountRequest) (*ledgerv1.Account, error) {
	return &ledgerv1.Account{Id: in.GetAccountId(), AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT,
		Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET}, nil
}
func (closedLedger) ListEntries(context.Context, *ledgerv1.ListEntriesRequest) (*ledgerv1.ListEntriesResponse, error) {
	return &ledgerv1.ListEntriesResponse{}, nil
}

type noPayments struct {
	paymentsv1.UnimplementedPaymentServiceServer
}

func (noPayments) ListPaymentsForReconciliation(context.Context, *paymentsv1.ListPaymentsForReconciliationRequest) (*paymentsv1.ListPaymentsForReconciliationResponse, error) {
	return &paymentsv1.ListPaymentsForReconciliationResponse{}, nil
}

type dropStore struct{}

func (dropStore) Save(context.Context, recon.Report, []byte, string) (recon.Saved, error) {
	return recon.Saved{Version: 1, New: true}, nil
}

// One reconciliation over the connections Dial makes (mutual TLS to a fake
// ledger, a fake payments and the real rail simulator) is one trace: a client
// span for each call under the run's span, and the rail's server span under
// its GET. The statement is asked for by IBAN in the query string, and that
// IBAN, the transfer's names and its UETR are in no span.
func TestReconciliationIsOneTrace(t *testing.T) {
	tp, exp := oteltest.New("recon")
	ca := mtlstest.NewCA(t, "mizan-test-ca")
	serve := func(name string, reg func(*grpc.Server)) string {
		tc, err := mtls.ServerConfig(ca.Issue(name))
		if err != nil {
			t.Fatal(err)
		}
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		s := grpc.NewServer(grpc.Creds(credentials.NewTLS(tc)))
		reg(s)
		go func() { _ = s.Serve(ln) }()
		t.Cleanup(s.Stop)
		return ln.Addr().String()
	}
	day := time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC)
	railFiles := ca.Issue("simulators")
	r, err := rail.New(rail.Config{Seed: 1, TLS: railFiles, BusinessDate: day, Tracing: tp, Participants: []rail.Participant{
		{BIC: "MIZNAEA0XXX", Name: "payments", StatementReaders: []string{"recon"}}, {BIC: "FKRLAEA0XXX", Name: "otherbank"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	rtls, err := mtls.ServerConfig(railFiles)
	if err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewUnstartedServer(r.Handler())
	rs.TLS = rtls
	rs.StartTLS()
	t.Cleanup(rs.Close)

	// One settled transfer, so the statement has an entry to look up.
	acct := func(n string) string {
		i, err := iban.New("AE", "999", "000000000000000"+n)
		if err != nil {
			t.Fatal(err)
		}
		return i.Electronic()
	}
	uetr, err := iso20022.NewUETR()
	if err != nil {
		t.Fatal(err)
	}
	ct := iso20022.CreditTransfer{MessageID: "MSG1", CreatedAt: day, SettlementMethod: iso20022.SettleCLRG, EndToEndID: "E2E1", UETR: uetr,
		Amount:   iso20022.Amount{Minor: 1250, Currency: "AED"},
		Debtor:   iso20022.Party{Name: "Layla Example", IBAN: acct("1"), AgentBIC: "MIZNAEA0XXX"},
		Creditor: iso20022.Party{Name: "Omar Sample", IBAN: acct("2"), AgentBIC: "FKRLAEA0XXX"}}
	body, err := iso20022.BuildCreditTransfer(ct)
	if err != nil {
		t.Fatal(err)
	}
	ptls, err := mtls.ClientConfig(ca.Issue("payments"), "simulators")
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, rs.URL+"/v1/pacs008", bytes.NewReader(body))
	resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: ptls}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if x, _ := r.Transfer(uetr); x.State == rail.StateSettled {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the transfer did not settle")
		}
	}
	time.Sleep(50 * time.Millisecond) // its server span ends just after the reply
	exp.Reset()

	files := ca.Issue("recon")
	c, err := recon.Dial(recon.Endpoints{
		LedgerAddr: serve("ledger", func(s *grpc.Server) { ledgerv1.RegisterLedgerServiceServer(s, closedLedger{}) }), LedgerServer: "ledger",
		PaymentsAddr: serve("payments", func(s *grpc.Server) { paymentsv1.RegisterPaymentServiceServer(s, noPayments{}) }), PaymentsServer: "payments",
		TLS: files, RailServer: "simulators", RailTLS: files}, tp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	const settlement = "0b5f8f1e-6f0e-4b8e-9f4a-2c1d3e4f5a6b"
	rec := recon.Reconciler{Rail: recon.RailStatements{BaseURL: rs.URL, Client: c.Rail, Accounts: []string{ct.Debtor.IBAN}},
		Ledger: recon.GRPCLedger{Client: c.Ledger, SettlementAccountID: settlement}, Payments: recon.GRPCPayments{Client: c.Payments},
		Store: dropStore{}, SettlementAccountID: settlement}
	ctx, end := otel.StartJob(t.Context(), tp, "recon.run")
	res, err := rec.Run(ctx, day)
	end(err)
	if err != nil {
		t.Fatal(err)
	}
	if res.Report.Breaks == 0 {
		t.Fatal("the transfer is not in the report: the statement was not read")
	}

	time.Sleep(50 * time.Millisecond)
	var root, get trace.SpanContext
	for _, s := range exp.GetSpans() {
		if s.Name == "recon.run" {
			root = s.SpanContext
		}
		if s.Name == "GET" && s.SpanKind == trace.SpanKindClient {
			get = s.SpanContext
		}
	}
	if !root.IsValid() {
		t.Fatal("no recon.run span")
	}
	clients := map[string]bool{}
	railServer := false
	var text strings.Builder
	for _, s := range exp.GetSpans() {
		if s.SpanContext.TraceID() != root.TraceID() {
			t.Errorf("span %q is in another trace", s.Name)
		}
		if s.SpanKind == trace.SpanKindClient {
			clients[s.Name] = true
			if s.Parent.SpanID() != root.SpanID() {
				t.Errorf("client span %q is not a child of recon.run", s.Name)
			}
		}
		if s.Name == "GET /v1/camt053" && s.SpanKind == trace.SpanKindServer && s.Parent.SpanID() == get.SpanID() {
			railServer = true
		}
		j, err := json.Marshal([]any{s.Name, s.Attributes, s.Events, s.Links, s.Status})
		if err != nil {
			t.Fatal(err)
		}
		text.Write(j)
	}
	for _, n := range []string{"mizan.ledger.v1.LedgerService/GetBusinessDay", "mizan.ledger.v1.LedgerService/ListEntries",
		"mizan.payments.v1.PaymentService/ListPaymentsForReconciliation", "GET"} {
		if !clients[n] {
			t.Errorf("no client span %s; have %v", n, clients)
		}
	}
	if !railServer {
		t.Error("the rail's server span is not under recon's GET")
	}
	for _, v := range []string{ct.Debtor.IBAN, ct.Creditor.IBAN, "Layla", "Omar", uetr, "account="} {
		if strings.Contains(text.String(), v) {
			t.Errorf("a span holds %q", v)
		}
	}
}
