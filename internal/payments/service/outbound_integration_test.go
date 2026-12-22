package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

const (
	mizanBIC = "MIZNAEA0XXX" // Mizan on the rail
	otherBIC = "FKRLAEA0XXX" // the payees' bank
	// A payee's name and the payer's reference, searched for in the logs.
	payeeName = "Omar Payeename Sample"
	outRef    = "Invoice 4471 for Omar"
)

// railEnv is the real rail simulator in process, over mutual TLS, calling
// the payments callback endpoint back.
type railEnv struct {
	rail     *rail.Rail
	callback string // URL of the payments callback
	url      string // the rail's participant API
	ca       *mtlstest.CA
	payments mtls.Files
	files    mtls.Files // the rail's own certificate ("simulators")
	handler  atomic.Pointer[http.Handler]
	// other submits as the other bank ("otherbank"), for inbound payments.
	other *railclient.Client
}

func (r *railEnv) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	h := r.handler.Load()
	if h == nil {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	(*h).ServeHTTP(w, req)
}

// newOutboundEnv is newEnv with the rail: the payments service submits to
// it with the "payments" certificate, and the rail calls the payments
// callback endpoint (the service's RailCallbackHandler) with "simulators".
func newOutboundEnv(t *testing.T) *env { return newOutboundEnvTraced(t, nil) }

// newOutboundEnvTraced is newOutboundEnv with tracing as in newEnvTraced,
// including the rail client's HTTP transport, the rail itself and the callback
// endpoint (one Provider for both services: the spans are told apart by name).
func newOutboundEnvTraced(t *testing.T, tp *otel.Provider) *env {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ca := mtlstest.NewCA(t, "mizan-test-ca")
	r := &railEnv{ca: ca, payments: ca.Issue("payments")}
	railFiles := ca.Issue("simulators")
	r.files = railFiles

	cbTLS, err := mtls.ServerConfig(r.payments)
	if err != nil {
		t.Fatal(err)
	}
	cb := httptest.NewUnstartedServer(r)
	cb.TLS = cbTLS
	cb.StartTLS()
	t.Cleanup(cb.Close)
	r.callback = cb.URL

	rl, err := rail.New(rail.Config{
		Participants: []rail.Participant{
			{BIC: mizanBIC, Name: "payments", CallbackURL: cb.URL},
			{BIC: otherBIC, Name: "otherbank"},
		},
		Seed: 1, TLS: railFiles, HangMax: 5 * time.Second, OutOfOrderGap: 30 * time.Millisecond, Tracing: tp,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rl.Close)
	r.rail = rl
	railTLS, err := mtls.ServerConfig(railFiles)
	if err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewUnstartedServer(rl.Handler())
	rs.TLS = railTLS
	rs.StartTLS()
	t.Cleanup(rs.Close)
	r.url = rs.URL
	otls, err := mtls.ClientConfig(ca.Issue("otherbank"), "simulators")
	if err != nil {
		t.Fatal(err)
	}
	if r.other, err = railclient.New(rs.URL, otls, 5*time.Second); err != nil {
		t.Fatal(err)
	}

	ctls, err := mtls.ClientConfig(r.payments, "simulators")
	if err != nil {
		t.Fatal(err)
	}
	// A short submit timeout, so the rail's timeout fault is quick.
	rc, err := railclient.New(rs.URL, ctls, time.Second, tp.HTTPTransport)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvTraced(t, tp, func(e *env, d *Deps) {
		cc, ok := d.Customers.(*customersclient.Client)
		if !ok {
			t.Fatalf("customers client %T", d.Customers)
		}
		e.originators = &originatorSwitch{Customers: d.Customers}
		d.Customers = e.originators
		d.Rail = toggleRail{Rail: rc, down: &e.returnsDown}
		d.RailConfig = RailConfig{BIC: mizanBIC, SettlementAccountID: uuid.MustParse(e.settlement),
			SuspenseAccountID: e.openSuspense(t)}
		d.Accounts = flakyResolver{AccountResolver: NewAccountResolver(cc), down: &e.lookupDown}
		d.Sanctions = testSanctions(t)
	})
	h := tp.HTTPHandler(e.svc.RailCallbackHandler("simulators"), "POST /")
	r.handler.Store(&h)
	e.rail = r
	return e
}

// originatorSwitch counts GetPaymentOriginator calls and can make them fail
// as if the customers service were down, or refuse as it refuses a frozen
// customer.
type originatorSwitch struct {
	Customers
	down   atomic.Bool
	refuse atomic.Bool
	calls  atomic.Int64
}

func (c *originatorSwitch) PaymentOriginator(ctx context.Context, actor string, cid, acct, pid uuid.UUID) (customersclient.Originator, error) {
	c.calls.Add(1)
	if c.down.Load() {
		return customersclient.Originator{}, status.Error(codes.Unavailable, "customers is down")
	}
	if c.refuse.Load() {
		return customersclient.Originator{}, customerserr.WithMetadata(codes.FailedPrecondition,
			customersv1.ErrorReason_ERROR_REASON_ORIGINATOR_NOT_ALLOWED, "refused by the test", map[string]string{"cause": "customer_frozen"})
	}
	return c.Customers.PaymentOriginator(ctx, actor, cid, acct, pid)
}

// railTransfer is the pacs.008 content the rail holds for a UETR.
func (e *env) railTransfer(t *testing.T, uetr string) iso20022.CreditTransfer {
	t.Helper()
	x, ok := e.rail.rail.Transfer(uetr)
	if !ok {
		t.Fatalf("the rail has no transfer %s", uetr)
	}
	return x.Transfer
}

// originatorAudits counts the customers audit rows of originator reads for
// a payment with an outcome.
func (e *env) originatorAudits(t *testing.T, pid, outcome string) int {
	t.Helper()
	var n int
	if err := e.cdb.Super.QueryRow(context.Background(), `SELECT count(*) FROM customers.audit_log
		WHERE action = 'pii.payment_originator' AND details->>'payment_id' = $1 AND details->>'outcome' = $2
		AND details->>'purpose' = 'payment_originator'`, pid, outcome).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// nameTruncatedAudit is the name_truncated detail of the payment's disclosed
// originator read ("true" or "false"; issue #168).
func (e *env) nameTruncatedAudit(t *testing.T, pid string) string {
	t.Helper()
	var v string
	if err := e.cdb.Super.QueryRow(context.Background(), `SELECT details->>'name_truncated' FROM customers.audit_log
		WHERE action = 'pii.payment_originator' AND details->>'payment_id' = $1 AND details->>'outcome' = 'disclosed'`,
		pid).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// payee saves a payee for the customer, the way P3.7 will (AddPayee, then
// a screening result), through the store as the api service would.
func (e *env) payee(t *testing.T, cid uuid.UUID, screening sqlcgen.PaymentsScreeningStatus) uuid.UUID {
	t.Helper()
	n := e.n.Add(1)
	ib, err := iban.New("AE", "033", fmt.Sprintf("%016d", 5_000_000+n))
	if err != nil {
		t.Fatal(err)
	}
	id := db.Identity{Service: API, Actor: actorOf(cid)}
	p, err := e.store.AddPayee(context.Background(), id, store.NewPayee{ID: uuid.New(), CustomerID: cid,
		Iban: ib.Electronic(), Name: payeeName, AgentBic: otherBIC})
	if err != nil {
		t.Fatal(err)
	}
	if screening != sqlcgen.PaymentsScreeningStatusNotScreened {
		if _, err := e.store.RecordPayeeScreening(context.Background(), db.Identity{Service: "payments", Actor: "system:screening"},
			p.ID, screening, "un-2026-12-01"); err != nil {
			t.Fatal(err)
		}
	}
	return p.ID
}

func outReq(key string, cid, from, payee uuid.UUID, amount int64) *paymentsv1.CreateOutboundPaymentRequest {
	return &paymentsv1.CreateOutboundPaymentRequest{IdempotencyKey: key, CustomerId: cid.String(),
		DebtorAccountId: from.String(), PayeeId: payee.String(), AmountMinor: amount, Currency: "AED", Reference: outRef}
}

// waitState polls the payment until it is in want, or fails after 15s.
func (e *env) waitState(t *testing.T, pid string, want paymentsv1.PaymentState) *paymentsv1.Payment {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		g, err := e.client.GetPayment(callAs(Console, "user:staff1", ""), &paymentsv1.GetPaymentRequest{PaymentId: pid})
		if err != nil {
			t.Fatal(err)
		}
		if g.GetPayment().GetState() == want {
			return g.GetPayment()
		}
		if time.Now().After(deadline) {
			t.Fatalf("payment %s is %s, want %s", pid, g.GetPayment().GetState(), want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *env) get(t *testing.T, pid string) *paymentsv1.Payment {
	t.Helper()
	g, err := e.client.GetPayment(callAs(Console, "user:staff1", ""), &paymentsv1.GetPaymentRequest{PaymentId: pid})
	if err != nil {
		t.Fatal(err)
	}
	return g.GetPayment()
}

// ledgerTxns counts the ledger transactions under a payment's derived key
// ("hold", "settle", "void").
func (e *env) ledgerTxns(t *testing.T, pid, step string) int {
	t.Helper()
	var n int
	if err := e.ldb.Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM ledger.transactions WHERE idempotency_key = $1`, "pay:"+pid+":"+step).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) balances(t *testing.T, acct uuid.UUID) (posted, pending int64) {
	t.Helper()
	a, err := e.ledger.GetAccount(callAs("prove", "system:test", ""), &ledgerv1.GetAccountRequest{AccountId: acct.String()})
	if err != nil {
		t.Fatal(err)
	}
	return a.GetPostedBalanceMinor(), a.GetPendingBalanceMinor()
}

// railRecords counts the rail's records of a UETR (it keeps one per UETR)
// and returns its state there.
func (e *env) railRecord(t *testing.T, uetr string) (int, rail.State) {
	t.Helper()
	n, st := 0, rail.State("")
	for _, x := range e.rail.rail.Transfers() {
		if x.UETR == uetr {
			n++
			st = x.State
		}
	}
	return n, st
}

// mizanPosition is Mizan's net settled position at the rail, in fils.
func (e *env) mizanPosition() int64 { return e.rail.rail.Position()["MIZNAEA0"]["AED"] }

func (e *env) rule(t *testing.T, r rail.Rule) {
	t.Helper()
	r.Participant, r.Remaining = mizanBIC, 1
	if _, err := e.rail.rail.AddRule(r); err != nil {
		t.Fatal(err)
	}
}

// recoverNow runs one recovery pass as if the lease had long passed.
func (e *env) recoverNow(t *testing.T) int {
	t.Helper()
	e.svc.lease.Store(int64(-time.Hour))
	defer e.svc.lease.Store(int64(testLease))
	n, err := e.svc.RecoverStale(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) railEvents(t *testing.T, pid, status string) int {
	t.Helper()
	var n int
	if err := e.pdb.Super.QueryRow(context.Background(), `SELECT count(*) FROM payments.payment_events
		WHERE payment_id = $1 AND rail_status::text = $2 AND (from_state IS DISTINCT FROM to_state)`, pid, status).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// settledEvents counts the moves into settled: one per payment, however
// many copies of the ACSC were applied. (railEvents counts every state
// change recorded while the status was ACSC, which includes a late
// held -> sent move that lands after the status was recorded.)
func (e *env) settledEvents(t *testing.T, pid string) int {
	t.Helper()
	var n int
	if err := e.pdb.Super.QueryRow(context.Background(), `SELECT count(*) FROM payments.payment_events
		WHERE payment_id = $1 AND to_state = 'settled'`, pid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOutboundPayments(t *testing.T) {
	e := newOutboundEnv(t)
	ctx := context.Background()
	payer := func(t *testing.T, fund int64) (uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		cid, acct := e.customer(t, true, fund)
		return cid, acct, e.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
	}

	t.Run("happy path: hold, send, ACSC, settle; balances; replay", func(t *testing.T) {
		cid, acct, payee := payer(t, 1000_00)
		pos := e.mizanPosition()
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-happy", cid, acct, payee, 250_00))
		if err != nil {
			t.Fatal(err)
		}
		p := r.GetPayment()
		if s := p.GetState(); s != paymentsv1.PaymentState_PAYMENT_STATE_SENT && s != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED {
			t.Fatalf("answered %s", s)
		}
		if p.GetKind() != paymentsv1.PaymentKind_PAYMENT_KIND_OUTBOUND || p.GetUetr() == "" || p.GetLedgerHoldId() == "" ||
			p.GetPayeeId() != payee.String() || !strings.Contains(p.GetCounterpartyIbanMasked(), "****") ||
			p.GetCounterpartyNameMasked() != "O*** P*** S***" || p.GetCounterpartyAgentBic() != otherBIC {
			t.Fatalf("%v", p)
		}
		s := e.waitState(t, p.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if s.GetRailStatus() != paymentsv1.RailStatus_RAIL_STATUS_ACSC || s.GetLedgerTransactionId() == "" {
			t.Fatalf("%v", s)
		}
		if posted, pending := e.balances(t, acct); posted != 750_00 || pending != 0 {
			t.Fatalf("debtor posted %d pending %d", posted, pending)
		}
		if e.ledgerTxns(t, p.GetId(), "hold") != 1 || e.ledgerTxns(t, p.GetId(), "settle") != 1 || e.ledgerTxns(t, p.GetId(), "void") != 0 {
			t.Fatal("want one hold and one settlement")
		}
		if n, st := e.railRecord(t, p.GetUetr()); n != 1 || st != rail.StateSettled || e.mizanPosition() != pos-250_00 {
			t.Fatalf("rail %d %s position %d", n, st, e.mizanPosition()-pos)
		}
		// The debtor is the customer, not the bank (issue #128, FATF R.16):
		// their name, their account's IBAN and their customer reference;
		// Mizan is the debtor agent only.
		var name, ib string
		if err := e.cdb.Super.QueryRow(ctx, `SELECT c.full_name, a.iban FROM customers.customers c
			JOIN customers.customer_accounts a ON a.customer_id = c.id WHERE a.ledger_account_id = $1`, acct).Scan(&name, &ib); err != nil {
			t.Fatal(err)
		}
		d := e.railTransfer(t, p.GetUetr()).Debtor
		want := iso20022.Party{Name: name, IBAN: ib, AgentBIC: mizanBIC,
			ID: iso20022.PersonID{ID: strings.ReplaceAll(cid.String(), "-", ""), Scheme: "CUST", Issuer: mizanBIC}}
		if d != want || strings.Contains(d.Name, "Mizan") {
			t.Fatalf("pacs.008 debtor = %+v, want %+v", d, want)
		}
		if e.originatorAudits(t, p.GetId(), "disclosed") != 1 {
			t.Fatal("want one audited originator read")
		}
		// Payments keeps none of it.
		var kept int
		if err := e.pdb.Super.QueryRow(ctx, `SELECT count(*) FROM payments.payments p
			WHERE strpos(row_to_json(p)::text, $1) > 0 OR strpos(row_to_json(p)::text, $2) > 0`, name, ib).Scan(&kept); err != nil || kept != 0 {
			t.Fatalf("payments stores the originator: %d %v", kept, err)
		}
		// The hold has no expiry (decision 4).
		var expires *time.Time
		if err := e.ldb.Owner.QueryRow(ctx, `SELECT expires_at FROM ledger.transactions WHERE id = $1`, p.GetLedgerHoldId()).Scan(&expires); err != nil || expires != nil {
			t.Fatalf("hold expires_at %v %v", expires, err)
		}
		rr, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-happy", cid, acct, payee, 250_00))
		if err != nil || !rr.GetReplayed() || rr.GetPayment().GetId() != p.GetId() {
			t.Fatalf("replay %v %v", rr, err)
		}
		if e.ledgerTxns(t, p.GetId(), "hold") != 1 {
			t.Fatal("the replay held again")
		}
		g, err := e.client.GetPayment(asCustomer(cid), &paymentsv1.GetPaymentRequest{PaymentId: p.GetId()})
		if err != nil || g.GetPayment().GetReference() != outRef {
			t.Fatalf("payer reads it: %v %v", g, err)
		}
	})

	// Issue #168: customers accepts legal names of up to 200 characters,
	// the pacs.008 Dbtr/Nm only 140. The originator name arrives shortened
	// (iso20022.TruncateName), so the payment settles instead of being
	// voided message_invalid; the stored name is unchanged and the audit row
	// records the shortening.
	t.Run("a 180-character legal name: sent shortened, settles", func(t *testing.T) {
		// Invented; 16 tokens, as screening allows.
		const long = "Mohammed bin Khalifah bin Sultan bin Hamdan bin Saeed bin Rashid bin Maktoum bin Butti bin " +
			"Suhail bin Obaidallah bin Theyaab bin Zayed bin Humaid Al Mazrouei Al Mansoori Al Dhaheri"
		cid, acct := e.customerNamed(t, long, true, 300_00)
		payee := e.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-long-name", cid, acct, payee, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		p := e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if p.GetRejectReason() != "" {
			t.Fatalf("%v", p)
		}
		want, truncated := iso20022.TruncateName(long)
		if !truncated {
			t.Fatal("the test name is not over 140 characters")
		}
		if d := e.railTransfer(t, p.GetUetr()).Debtor; d.Name != want || len(d.Name) > 140 || !strings.HasPrefix(long, d.Name+" ") {
			t.Fatalf("pacs.008 Dbtr/Nm = %q (%d)", d.Name, len(d.Name))
		}
		var stored string
		if err := e.cdb.Super.QueryRow(ctx, `SELECT full_name FROM customers.customers WHERE id = $1`, cid).Scan(&stored); err != nil ||
			stored != long {
			t.Fatalf("stored name changed: %q %v", stored, err)
		}
		if e.originatorAudits(t, p.GetId(), "disclosed") != 1 || e.nameTruncatedAudit(t, p.GetId()) != "true" {
			t.Fatalf("audit: want one disclosed read with name_truncated true, got %q", e.nameTruncatedAudit(t, p.GetId()))
		}
	})

	t.Run("a name of 140 characters or fewer is sent whole", func(t *testing.T) {
		cid, acct, payee := payer(t, 300_00)
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-short-name", cid, acct, payee, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		p := e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if got := e.nameTruncatedAudit(t, p.GetId()); got != "false" {
			t.Fatalf("name_truncated = %q", got)
		}
	})

	t.Run("RJCT: hold voided, funds back", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		e.rule(t, rail.Rule{Mode: rail.ModeFail, Code: "AC04"})
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-rjct", cid, acct, payee, 200_00))
		if err != nil {
			t.Fatal(err)
		}
		v := e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_VOIDED)
		if v.GetRailStatus() != paymentsv1.RailStatus_RAIL_STATUS_RJCT || v.GetRailReasonCode() != "AC04" ||
			v.GetRejectReason() != "rail_rejected" || v.GetLedgerVoidId() == "" {
			t.Fatalf("%v", v)
		}
		if posted, pending := e.balances(t, acct); posted != 500_00 || pending != 0 {
			t.Fatalf("debtor posted %d pending %d", posted, pending)
		}
		if e.ledgerTxns(t, v.GetId(), "settle") != 0 || e.ledgerTxns(t, v.GetId(), "void") != 1 {
			t.Fatal("want one void, no settlement")
		}
		// A repeated RJCT is a duplicate; an ACSC now is an incident, not applied.
		sr := iso20022.StatusReport{OriginalUETR: v.GetUetr(), OriginalEndToEndID: v.GetEndToEndId(), Status: iso20022.StatusRJCT, ReasonCode: "AC04"}
		if res, err := e.svc.ApplyStatusReport(ctx, sr); err != nil || res != StatusDuplicate {
			t.Fatalf("%s %v", res, err)
		}
		sr.Status, sr.ReasonCode = iso20022.StatusACSC, ""
		if res, err := e.svc.ApplyStatusReport(ctx, sr); err != nil || res != StatusIncident {
			t.Fatalf("%s %v", res, err)
		}
		if e.get(t, v.GetId()).GetState() != paymentsv1.PaymentState_PAYMENT_STATE_VOIDED || e.ledgerTxns(t, v.GetId(), "settle") != 0 {
			t.Fatal("ACSC after the void was applied")
		}
	})

	t.Run("timeout: unknown, hold kept through hold expiry, a later ACSC settles", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		pos := e.mizanPosition()
		e.rule(t, rail.Rule{Mode: rail.ModeTimeout})
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-timeout", cid, acct, payee, 300_00))
		if err != nil {
			t.Fatal(err)
		}
		p := r.GetPayment()
		if p.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_UNKNOWN {
			t.Fatalf("answered %s", p.GetState())
		}
		// The rail settled it silently; the payment does not know.
		deadline := time.Now().Add(10 * time.Second)
		for _, st := e.railRecord(t, p.GetUetr()); st != rail.StateSettled; _, st = e.railRecord(t, p.GetUetr()) {
			if time.Now().After(deadline) {
				t.Fatalf("rail state %s", st)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if posted, pending := e.balances(t, acct); posted != 500_00 || pending != 300_00 {
			t.Fatalf("debtor posted %d pending %d: the hold must stay", posted, pending)
		}

		// The ledger's hold-expiry worker releases an expiring hold, but not
		// the outbound one, which has no expiry.
		ctl, err := e.ledger.CreateHold(callAs("payments", "system:test", ""), &ledgerv1.CreateHoldRequest{
			IdempotencyKey: "control-" + uuid.NewString(), Code: "payment_out",
			Entries: []*ledgerv1.Entry{
				{AccountId: acct.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 1_00, Currency: "AED"},
				{AccountId: e.settlement, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: 1_00, Currency: "AED"},
			}, ExpiresAt: timestamppb.New(time.Now().Add(time.Second))})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		var expired int
		if err := e.ldb.Owner.QueryRow(ctx, `SELECT ledger.expire_holds(1000)`).Scan(&expired); err != nil || expired < 1 {
			t.Fatalf("expire_holds %d %v", expired, err)
		}
		var resolved int
		if err := e.ldb.Owner.QueryRow(ctx, `SELECT count(*) FROM ledger.transactions WHERE pending_id = $1`, ctl.GetId()).Scan(&resolved); err != nil || resolved != 1 {
			t.Fatalf("control hold not expired: %d %v", resolved, err)
		}
		if err := e.ldb.Owner.QueryRow(ctx, `SELECT count(*) FROM ledger.transactions WHERE pending_id = $1`, p.GetLedgerHoldId()).Scan(&resolved); err != nil || resolved != 0 {
			t.Fatalf("the outbound hold was released by the expiry worker: %d %v", resolved, err)
		}
		if _, pending := e.balances(t, acct); pending != 300_00 {
			t.Fatalf("pending %d", pending)
		}

		// Recovery resubmits the same UETR; the rail re-delivers ACSC.
		e.recoverNow(t)
		s := e.waitState(t, p.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if s.GetRailStatus() != paymentsv1.RailStatus_RAIL_STATUS_ACSC {
			t.Fatalf("%v", s)
		}
		if posted, pending := e.balances(t, acct); posted != 200_00 || pending != 0 {
			t.Fatalf("debtor posted %d pending %d", posted, pending)
		}
		if n, _ := e.railRecord(t, p.GetUetr()); n != 1 || e.mizanPosition() != pos-300_00 || e.ledgerTxns(t, p.GetId(), "settle") != 1 {
			t.Fatalf("rail records %d, position %d", n, e.mizanPosition()-pos)
		}
	})

	t.Run("duplicate pacs.002: applied once", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		e.rule(t, rail.Rule{Mode: rail.ModeDuplicate})
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-dup", cid, acct, payee, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		p := e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		time.Sleep(300 * time.Millisecond) // let the second copy land (the checks below hold whenever it does)
		// One settle at the ledger and one move into settled. Not "one ACSC
		// event": a held -> sent move that lands after the ACSC was recorded
		// is also recorded with ACSC (finishOnRail then settles from sent),
		// so two ACSC events can be one application of one status.
		settles, moves, acsc := e.ledgerTxns(t, p.GetId(), "settle"), e.settledEvents(t, p.GetId()), e.railEvents(t, p.GetId(), "ACSC")
		if settles != 1 || moves != 1 {
			t.Fatalf("the duplicate was applied: %d settle ledger txns, %d moves into settled (want 1 and 1); %d ACSC state-change events", settles, moves, acsc)
		}
		sr := iso20022.StatusReport{OriginalUETR: p.GetUetr(), OriginalEndToEndID: p.GetEndToEndId(), Status: iso20022.StatusACSC}
		if res, err := e.svc.ApplyStatusReport(ctx, sr); err != nil || res != StatusDuplicate {
			t.Fatalf("%s %v", res, err)
		}
		if posted, _ := e.balances(t, acct); posted != 400_00 {
			t.Fatalf("posted %d", posted)
		}
	})

	t.Run("the same pacs.002 applied concurrently: settled once", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		e.rule(t, rail.Rule{Mode: rail.ModeDrop}) // sent, and no status yet
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-dup-conc", cid, acct, payee, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		p := r.GetPayment()
		sr := iso20022.StatusReport{OriginalUETR: p.GetUetr(), OriginalEndToEndID: p.GetEndToEndId(), Status: iso20022.StatusACSC}
		const n = 8
		var ready, done sync.WaitGroup
		start := make(chan struct{})
		results := make([]StatusResult, n)
		errs := make([]error, n)
		ready.Add(n)
		done.Add(n)
		for i := range n {
			go func() {
				defer done.Done()
				ready.Done()
				<-start
				results[i], errs[i] = e.svc.ApplyStatusReport(ctx, sr)
			}()
		}
		ready.Wait()
		close(start)
		done.Wait()
		for i := range n {
			if errs[i] != nil || (results[i] != StatusApplied && results[i] != StatusDuplicate) {
				t.Fatalf("copy %d: %s %v", i, results[i], errs[i])
			}
		}
		if g := e.get(t, p.GetId()); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED {
			t.Fatalf("%s", g.GetState())
		}
		settles, events := e.ledgerTxns(t, p.GetId(), "settle"), e.settledEvents(t, p.GetId())
		if settles != 1 || events != 1 {
			t.Fatalf("%d settle ledger txns, %d sent->settled events (want 1 and 1); results %v", settles, events, results)
		}
		if posted, pending := e.balances(t, acct); posted != 400_00 || pending != 0 {
			t.Fatalf("posted %d pending %d", posted, pending)
		}
	})

	t.Run("out of order: PDNG after ACSC ignored; RJCT after ACSC refused as an incident", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		e.rule(t, rail.Rule{Mode: rail.ModeOutOfOrder})
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-ooo", cid, acct, payee, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		p := e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		time.Sleep(300 * time.Millisecond) // the PDNG comes 30ms after the ACSC
		if g := e.get(t, p.GetId()); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED ||
			g.GetRailStatus() != paymentsv1.RailStatus_RAIL_STATUS_ACSC {
			t.Fatalf("%v", g)
		}
		sr := iso20022.StatusReport{OriginalUETR: p.GetUetr(), OriginalEndToEndID: p.GetEndToEndId(), Status: iso20022.StatusRJCT, ReasonCode: "AM04"}
		if res, err := e.svc.ApplyStatusReport(ctx, sr); err != nil || res != StatusIncident {
			t.Fatalf("%s %v", res, err)
		}
		if g := e.get(t, p.GetId()); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED || e.ledgerTxns(t, p.GetId(), "void") != 0 {
			t.Fatalf("RJCT after ACSC was applied: %v", g)
		}
		if !strings.Contains(e.logs.String(), `"incident":"rjct_after_acsc"`) {
			t.Fatal("the incident was not logged")
		}
		if posted, _ := e.balances(t, acct); posted != 400_00 {
			t.Fatalf("posted %d", posted)
		}
	})

	t.Run("late ACSC after unknown settles", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		e.rule(t, rail.Rule{Mode: rail.ModeLateACSC, Delay: rail.Duration(2 * time.Second)})
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-late", cid, acct, payee, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		p := r.GetPayment()
		if p.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SENT {
			t.Fatalf("answered %s", p.GetState())
		}
		e.recoverNow(t) // no status in time: sent -> unknown
		if g := e.get(t, p.GetId()); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_UNKNOWN {
			t.Fatalf("%s", g.GetState())
		}
		if _, pending := e.balances(t, acct); pending != 100_00 {
			t.Fatalf("pending %d", pending)
		}
		e.waitState(t, p.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if posted, pending := e.balances(t, acct); posted != 400_00 || pending != 0 {
			t.Fatalf("posted %d pending %d", posted, pending)
		}
	})

	t.Run("drop: sent, then unknown with the hold kept, then resolved by resubmission", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		pos := e.mizanPosition()
		e.rule(t, rail.Rule{Mode: rail.ModeDrop})
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-drop", cid, acct, payee, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		p := r.GetPayment()
		time.Sleep(200 * time.Millisecond)
		if g := e.get(t, p.GetId()); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SENT {
			t.Fatalf("%s", g.GetState())
		}
		e.recoverNow(t)
		if g := e.get(t, p.GetId()); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_UNKNOWN {
			t.Fatalf("%s", g.GetState())
		}
		if _, pending := e.balances(t, acct); pending != 100_00 {
			t.Fatalf("pending %d", pending)
		}
		e.recoverNow(t) // resubmits: the rail processes the dropped UETR again
		e.waitState(t, p.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if n, _ := e.railRecord(t, p.GetUetr()); n != 1 || e.mizanPosition() != pos-100_00 || e.ledgerTxns(t, p.GetId(), "hold") != 1 {
			t.Fatalf("rail records %d position %d", n, e.mizanPosition()-pos)
		}
	})

	t.Run("ACSC recorded, then a resubmission moves unknown -> sent before the settle: still settles", func(t *testing.T) {
		// The race behind the flaky drop and crash subtests: the callback
		// records ACSC on the unknown payment, the poll that resubmitted it
		// moves it unknown -> sent, and only then does the callback's settle
		// try unknown -> settled.
		cid, acct, payee := payer(t, 500_00)
		e.rule(t, rail.Rule{Mode: rail.ModeDrop})
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-race", cid, acct, payee, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		pid := uuid.MustParse(r.GetPayment().GetId())
		time.Sleep(200 * time.Millisecond)
		e.recoverNow(t) // sent -> unknown
		id := db.Identity{Service: "payments", Actor: RailActor}
		p, err := e.svc.store.SetRailStatus(ctx, id, store.RailStatusUpdate{ID: pid, State: store.StateUnknown,
			RailStatus: sqlcgen.NullPaymentsRailStatus{PaymentsRailStatus: store.RailACSC, Valid: true}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.store.TransitionPayment(ctx, id, store.Transition{ID: pid, FromState: store.StateUnknown,
			ToState: store.StateSent}, nil); err != nil {
			t.Fatal(err)
		}
		q, err := e.svc.finishOnRail(ctx, id, p) // p is the unknown row the callback read
		if err != nil || q.State != store.StateSettled {
			t.Fatalf("%s %v", q.State, err)
		}
		if posted, pending := e.balances(t, acct); posted != 400_00 || pending != 0 || e.ledgerTxns(t, pid.String(), "settle") != 1 {
			t.Fatalf("posted %d pending %d", posted, pending)
		}
	})

	t.Run("crash after the hold is recorded, before the send: recovery sends once", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		pos := e.mizanPosition()
		point := "before_send"
		e.crashAt.Store(&point)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-crash1", cid, acct, payee, 100_00))
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		var pid, uetr string
		if err := e.pdb.Super.QueryRow(ctx, `SELECT p.id::text, p.uetr, p.state::text = 'held' FROM payments.payments p
			JOIN payments.idempotency_keys k ON k.payment_id = p.id WHERE k.key = 'out-crash1'`).Scan(&pid, &uetr, new(bool)); err != nil {
			t.Fatal(err)
		}
		if g := e.get(t, pid); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_HELD {
			t.Fatalf("%s", g.GetState())
		}
		if n, _ := e.railRecord(t, uetr); n != 0 {
			t.Fatal("sent before the crash")
		}
		e.recoverNow(t)
		e.waitState(t, pid, paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if n, _ := e.railRecord(t, uetr); n != 1 || e.mizanPosition() != pos-100_00 || e.ledgerTxns(t, pid, "hold") != 1 {
			t.Fatalf("rail records %d position %d", n, e.mizanPosition()-pos)
		}
		if st, _ := e.keyState(t, "out-crash1"); st != "completed" {
			t.Fatalf("key %s", st)
		}
		rr, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-crash1", cid, acct, payee, 100_00))
		if err != nil || !rr.GetReplayed() || rr.GetPayment().GetId() != pid {
			t.Fatalf("%v %v", rr, err)
		}
	})

	t.Run("crash after the ledger hold, before recording it: one hold", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		point := "after_hold"
		e.crashAt.Store(&point)
		req := outReq("out-crash2", cid, acct, payee, 100_00)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), req)
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		if _, pending := e.balances(t, acct); pending != 100_00 {
			t.Fatalf("pending %d: the ledger hold was not made", pending)
		}
		// The client's retry after the lease takes over: same hold key.
		e.svc.lease.Store(int64(-time.Hour))
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), req)
		e.svc.lease.Store(int64(testLease))
		if err != nil {
			t.Fatal(err)
		}
		p := e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if e.ledgerTxns(t, p.GetId(), "hold") != 1 {
			t.Fatal("held twice")
		}
		if posted, pending := e.balances(t, acct); posted != 400_00 || pending != 0 {
			t.Fatalf("posted %d pending %d", posted, pending)
		}
	})

	t.Run("crash after the send, before recording it: the retry neither holds nor settles twice", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		pos := e.mizanPosition()
		// The rail answers after a pause, so the retry's resubmission finds
		// the transfer still in flight.
		e.rule(t, rail.Rule{Mode: rail.ModeDelay, Delay: rail.Duration(time.Second)})
		point := "after_send"
		e.crashAt.Store(&point)
		req := outReq("out-crash3", cid, acct, payee, 100_00)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), req)
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		e.svc.lease.Store(int64(-time.Hour))
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), req)
		e.svc.lease.Store(int64(testLease))
		if err != nil {
			t.Fatal(err)
		}
		p := e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		time.Sleep(200 * time.Millisecond)
		if n, _ := e.railRecord(t, p.GetUetr()); n != 1 || e.mizanPosition() != pos-100_00 {
			t.Fatalf("rail records %d position %d", n, e.mizanPosition()-pos)
		}
		if e.ledgerTxns(t, p.GetId(), "hold") != 1 || e.ledgerTxns(t, p.GetId(), "settle") != 1 {
			t.Fatal("want one hold and one settlement")
		}
		if posted, pending := e.balances(t, acct); posted != 400_00 || pending != 0 {
			t.Fatalf("posted %d pending %d", posted, pending)
		}
	})

	t.Run("customers down at the send: nothing sent, the hold kept, recovery sends", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		e.originators.down.Store(true)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-orig-down", cid, acct, payee, 100_00))
		e.originators.down.Store(false)
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		var pid, uetr string
		if err := e.pdb.Super.QueryRow(ctx, `SELECT p.id::text, p.uetr FROM payments.payments p
			JOIN payments.idempotency_keys k ON k.payment_id = p.id WHERE k.key = 'out-orig-down'`).Scan(&pid, &uetr); err != nil {
			t.Fatal(err)
		}
		if g := e.get(t, pid); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_HELD {
			t.Fatalf("%s", g.GetState())
		}
		if n, _ := e.railRecord(t, uetr); n != 0 {
			t.Fatal("sent without an originator")
		}
		if _, pending := e.balances(t, acct); pending != 100_00 {
			t.Fatalf("hold %d", pending)
		}
		e.recoverNow(t)
		e.waitState(t, pid, paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		if n, _ := e.railRecord(t, uetr); n != 1 || e.ledgerTxns(t, pid, "hold") != 1 {
			t.Fatalf("rail records %d", n)
		}
	})

	t.Run("originator refused at the send (customer suspended after the hold): voided, nothing sent", func(t *testing.T) {
		cid, acct, payee := payer(t, 500_00)
		point := "before_send"
		e.crashAt.Store(&point)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-orig-refused", cid, acct, payee, 100_00))
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		var pid, uetr string
		if err := e.pdb.Super.QueryRow(ctx, `SELECT p.id::text, p.uetr FROM payments.payments p
			JOIN payments.idempotency_keys k ON k.payment_id = p.id WHERE k.key = 'out-orig-refused'`).Scan(&pid, &uetr); err != nil {
			t.Fatal(err)
		}
		e.suspend(t, cid)
		e.recoverNow(t)
		g := e.waitState(t, pid, paymentsv1.PaymentState_PAYMENT_STATE_VOIDED)
		if g.GetRejectReason() != "originator_customer_suspended" {
			t.Fatalf("reason %q", g.GetRejectReason())
		}
		if n, _ := e.railRecord(t, uetr); n != 0 {
			t.Fatal("sent for a refused originator")
		}
		if posted, pending := e.balances(t, acct); posted != 500_00 || pending != 0 || e.ledgerTxns(t, pid, "void") != 1 {
			t.Fatalf("posted %d pending %d", posted, pending)
		}
		if e.originatorAudits(t, pid, "customer_suspended") != 1 {
			t.Fatal("the refusal is not audited")
		}
		if st, _ := e.keyState(t, "out-orig-refused"); st != "completed" {
			t.Fatalf("key %s", st)
		}
	})

	t.Run("insufficient funds at the hold: rejected, nothing sent", func(t *testing.T) {
		cid, acct, payee := payer(t, 10_00)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-funds", cid, acct, payee, 20_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS)
		g := e.get(t, paymentID(err))
		if g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_REJECTED || g.GetRejectReason() != "insufficient_funds" {
			t.Fatalf("%v", g)
		}
		if n, _ := e.railRecord(t, g.GetUetr()); n != 0 || e.ledgerTxns(t, g.GetId(), "hold") != 0 {
			t.Fatal("something reached the rail or the ledger")
		}
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-funds", cid, acct, payee, 20_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS)
	})

	t.Run("limits apply to outbound payments, and count them", func(t *testing.T) {
		// 50,000 AED payments to a payee added a moment ago: the fraud
		// rules for new payees are not what this test is about.
		e.useFraudRules(t, func(c *fraud.Config) {
			c.NewPayeeCap.Enabled, c.NewPayeeAmount.Enabled, c.CoolingOffFirst.Enabled = false, false, false
		})
		cid, acct, payee := payer(t, 200_000_00)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-lim-0", cid, acct, payee, 50_000_01))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_LIMIT_EXCEEDED)
		if paymentserr.Info(err).GetMetadata()["limit"] != "single_payment" {
			t.Fatalf("%v", err)
		}
		for i := 1; i <= 2; i++ {
			r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq(fmt.Sprintf("out-lim-%d", i), cid, acct, payee, 50_000_00))
			if err != nil {
				t.Fatal(err)
			}
			e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
		}
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-lim-3", cid, acct, payee, 1))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_LIMIT_EXCEEDED)
		if paymentserr.Info(err).GetMetadata()["limit"] != "daily_outflow" {
			t.Fatalf("%v", err)
		}
		if n, _ := e.railRecord(t, e.get(t, paymentID(err)).GetUetr()); n != 0 {
			t.Fatal("a refused payment reached the rail")
		}
	})

	t.Run("payee checks: unscreened refused, another customer's not found", func(t *testing.T) {
		cid, acct := e.customer(t, true, 500_00)
		unscreened := e.payee(t, cid, sqlcgen.PaymentsScreeningStatusNotScreened)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-payee-1", cid, acct, unscreened, 1_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_SCREENED)
		if paymentserr.Info(err).GetMetadata()["screening"] != "not_screened" {
			t.Fatalf("%v", err)
		}
		match := e.payee(t, cid, sqlcgen.PaymentsScreeningStatusPotentialMatch)
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-payee-2", cid, acct, match, 1_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_SCREENED)

		other, _ := e.customer(t, true, 0)
		theirs := e.payee(t, other, sqlcgen.PaymentsScreeningStatusClear)
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), outReq("out-payee-3", cid, acct, theirs, 1_00))
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_FOUND)
		var keys int
		if err := e.pdb.Super.QueryRow(ctx, `SELECT count(*) FROM payments.idempotency_keys WHERE key = 'out-payee-3'`).Scan(&keys); err != nil || keys != 0 {
			t.Fatalf("a refused begin left a key: %d %v", keys, err)
		}
		if posted, pending := e.balances(t, acct); posted != 500_00 || pending != 0 {
			t.Fatalf("posted %d pending %d", posted, pending)
		}
	})

	t.Run("authorisation", func(t *testing.T) {
		cid, acct, payee := payer(t, 0)
		bob, _ := e.customer(t, true, 0)
		req := outReq("out-authz", cid, acct, payee, 1)
		for _, c := range []struct {
			ctx    context.Context
			code   codes.Code
			reason paymentsv1.ErrorReason
		}{
			{callAs(Console, "user:staff1", ""), codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED},
			{callAs("customers", "system:x", ""), codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED},
			{asCustomer(bob), codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH},
			// The customer plane carries customer actors only: refused before actFor.
			{callAs(API, "user:staff1", "mobile-app"), codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING},
		} {
			_, err := e.client.CreateOutboundPayment(c.ctx, req)
			wantReason(t, err, c.code, c.reason)
		}

		// The callback hears only the rail's certificate.
		tc, err := mtls.ClientConfig(e.rail.ca.Issue("payments"), "payments")
		if err != nil {
			t.Fatal(err)
		}
		hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}
		hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.rail.callback, strings.NewReader("<x/>"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(hreq)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("callback from a non-rail certificate: %d", resp.StatusCode)
		}
	})

	t.Run("no personal data in the logs", func(t *testing.T) {
		logs := e.logs.String()
		if !strings.Contains(logs, "outbound payment settled") {
			t.Fatal("logs not captured")
		}
		rows, err := e.pdb.Super.Query(ctx, `SELECT iban FROM payments.payees`)
		if err != nil {
			t.Fatal(err)
		}
		ibans, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ibans) == 0 {
			t.Fatalf("ibans %v %v", ibans, err)
		}
		crows, err := e.cdb.Super.Query(ctx, `SELECT iban FROM customers.customer_accounts`)
		if err != nil {
			t.Fatal(err)
		}
		cibans, err := pgx.CollectRows(crows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		nrows, err := e.cdb.Super.Query(ctx, `SELECT full_name FROM customers.customers`)
		if err != nil {
			t.Fatal(err)
		}
		names, err := pgx.CollectRows(nrows, pgx.RowTo[string])
		if err != nil || len(names) == 0 {
			t.Fatalf("names %v %v", names, err)
		}
		// The originators' names and IBANs (sent in every pacs.008) too.
		secrets := append(append(append(ibans, cibans...), names...), payeeName, "Payeename", outRef, "Invoice 4471", "Mariam", "Testcustomer")
		for _, secret := range secrets {
			if strings.Contains(logs, secret) {
				t.Fatalf("logs contain %q", secret)
			}
		}
	})
}
