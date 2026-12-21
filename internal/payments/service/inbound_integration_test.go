package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/sanctions"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// Names of inbound senders, against the synthetic UN list
// (internal/screening/testdata/un_list.xml).
const (
	clearSender     = "Layla Sendername Sample"
	listedSender    = "Mohammed Tarvekh Belqadir" // every token of a listed name: a match
	potentialSender = "Mohammed Belqadir"         // two of its three tokens: a potential match
	inRef           = "Rent December flat 12"
)

// customersDBResolver resolves a Mizan IBAN by reading the customers
// database, exactly what the customers ResolveAccount RPC proposed in
// docs/design/payments.md would read (customer_accounts by its unique
// IBAN, and the customer's status). It stands in for that RPC, which does
// not exist yet.
type customersDBResolver struct{ db *pgxpool.Pool }

func (r customersDBResolver) ResolveAccount(ctx context.Context, _, ib string) (ResolvedAccount, error) {
	var (
		out    ResolvedAccount
		status string
	)
	err := r.db.QueryRow(ctx, `SELECT ca.customer_id, ca.ledger_account_id, ca.currency, c.status::text
		FROM customers.customer_accounts ca JOIN customers.customers c ON c.id = ca.customer_id
		WHERE ca.iban = $1`, ib).Scan(&out.CustomerID, &out.AccountID, &out.Currency, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrAccountNotFound
	}
	out.CustomerClosed = status == "closed"
	return out, err
}

func testSanctions(t *testing.T) *sanctions.List {
	t.Helper()
	l, err := sanctions.LoadUNFile(filepath.Join(paymentstest.RepoRoot(t), "internal", "screening", "testdata", "un_list.xml"),
		screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// openSuspense opens the suspense account inbound payments wait in, and
// adds the ledger transaction code that moves money into it: exactly the
// row ledger migration 00004 is to add (docs/design/payments.md, "Needed
// from the ledger"); this repository's ledger does not have it yet.
func (e *env) openSuspense(t *testing.T) uuid.UUID {
	t.Helper()
	if _, err := e.ldb.Owner.Exec(context.Background(), `INSERT INTO ledger.txn_codes VALUES
		('payment_suspense', 'Inbound payment held in suspense while compliance reviews it, or released from it',
		 '{payments}', '{posted}', '{customer,settlement,suspense}')`); err != nil {
		t.Fatal(err)
	}
	a, err := e.ledger.OpenAccount(callAs("prove", "system:test", ""), &ledgerv1.OpenAccountRequest{
		Code: "suspense:test:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SUSPENSE, Currency: "AED"})
	if err != nil {
		t.Fatal(err)
	}
	return uuid.MustParse(a.GetId())
}

// ibanOf reads a customer account's IBAN from the customers database.
func (e *env) ibanOf(t *testing.T, acct uuid.UUID) string {
	t.Helper()
	var s string
	if err := e.cdb.Super.QueryRow(context.Background(), `SELECT iban FROM customers.customer_accounts
		WHERE ledger_account_id = $1`, acct).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// inbound is a pacs.008 from the other bank to creditorIBAN at Mizan.
func (e *env) inbound(t *testing.T, creditorIBAN, sender string, amount int64) iso20022.CreditTransfer {
	t.Helper()
	n := e.n.Add(1)
	u, err := iso20022.NewUETR()
	if err != nil {
		t.Fatal(err)
	}
	debtor, err := iban.New("AE", "033", fmt.Sprintf("%016d", 7_000_000+n))
	if err != nil {
		t.Fatal(err)
	}
	return iso20022.CreditTransfer{
		MessageID: fmt.Sprintf("FKRL%010d", n), CreatedAt: time.Now().UTC().Truncate(time.Second),
		SettlementMethod: iso20022.SettleCLRG, EndToEndID: fmt.Sprintf("FK-E2E-%d", n), UETR: u,
		Amount:         iso20022.Amount{Minor: amount, Currency: "AED"},
		Debtor:         iso20022.Party{Name: sender, IBAN: debtor.Electronic(), AgentBIC: otherBIC},
		Creditor:       iso20022.Party{Name: "Mizan Customer", IBAN: creditorIBAN, AgentBIC: mizanBIC},
		RemittanceInfo: inRef,
	}
}

// sendViaRail submits ct to the rail as the other bank; the rail settles
// it and delivers it to payments' callback.
func (e *env) sendViaRail(t *testing.T, ct iso20022.CreditTransfer) {
	t.Helper()
	body, err := iso20022.BuildCreditTransfer(ct)
	if err != nil {
		t.Fatal(err)
	}
	if o, err := e.rail.other.Submit(context.Background(), body); o != railclient.Accepted {
		t.Fatalf("rail did not accept: %s %v", o, err)
	}
}

// deliver POSTs a message to payments' callback as the rail would (the
// "simulators" certificate), and returns the HTTP status and body.
func (e *env) deliver(t *testing.T, kind string, body []byte) (int, string) {
	t.Helper()
	ctls, err := mtls.ClientConfig(e.rail.files, "payments")
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: ctls}}
	defer c.CloseIdleConnections()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.rail.callback, bytes.NewReader(body))
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	req.Header.Set(MessageHeader, kind)
	resp, err := c.Do(req)
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// waitUETR waits until payments has the payment with uetr in want.
func (e *env) waitUETR(t *testing.T, uetr string, want store.PaymentState) store.Payment {
	t.Helper()
	id := db.Identity{Service: "payments", Actor: "system:test"}
	deadline := time.Now().Add(15 * time.Second)
	for {
		p, err := e.store.GetPaymentByUETR(context.Background(), id, uetr)
		if err == nil && p.State == want {
			return p
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("payment with UETR %s: %s %v, want %s", uetr, p.State, err, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *env) inboundReturn(t *testing.T, pid uuid.UUID) store.InboundReturn {
	t.Helper()
	r, err := e.store.GetInboundReturn(context.Background(), db.Identity{Service: "payments", Actor: "system:test"}, pid)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (e *env) countByUETR(t *testing.T, uetr string) int {
	t.Helper()
	var n int
	if err := e.pdb.Super.QueryRow(context.Background(), `SELECT count(*) FROM payments.payments WHERE uetr = $1`, uetr).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestInboundPayments(t *testing.T) {
	e := newOutboundEnv(t)
	ctx := context.Background()

	t.Run("credited through the rail; delivered again, credited once", func(t *testing.T) {
		cid, acct := e.customer(t, true, 0)
		pos := e.mizanPosition()
		ct := e.inbound(t, e.ibanOf(t, acct), clearSender, 300_00)
		e.sendViaRail(t, ct)
		p := e.waitUETR(t, ct.UETR, store.StateSettled)
		if p.Kind != store.KindInbound || uuid.UUID(p.CustomerID.Bytes) != cid || uuid.UUID(p.CreditorAccountID.Bytes) != acct ||
			p.ScreeningStatus.PaymentsScreeningStatus != sqlcgen.PaymentsScreeningStatusClear || !p.LedgerTxnID.Valid {
			t.Fatalf("%+v", p)
		}
		if got := e.balance(t, acct); got != 300_00 {
			t.Fatalf("customer balance %d", got)
		}
		if e.mizanPosition() != pos+300_00 {
			t.Fatalf("rail position moved %d", e.mizanPosition()-pos)
		}
		// The rail never delivers twice, but a second delivery (and eight at
		// once) must not credit again.
		body, err := iso20022.BuildCreditTransfer(ct)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		results := make([]string, 8)
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				code, b := e.deliver(t, "pacs.008", body)
				results[i] = fmt.Sprint(code, " ", b)
			}(i)
		}
		wg.Wait()
		for _, r := range results {
			if r != "200 credited" {
				t.Fatalf("redelivery answered %q", r)
			}
		}
		if e.countByUETR(t, ct.UETR) != 1 || e.postings(t, p.ID.String()) != 1 || e.balance(t, acct) != 300_00 {
			t.Fatal("credited more than once")
		}
		// The customer sees it, masked, with the payer's reference.
		g, err := e.client.GetPayment(asCustomer(cid), &paymentsv1.GetPaymentRequest{PaymentId: p.ID.String()})
		if err != nil {
			t.Fatal(err)
		}
		gp := g.GetPayment()
		if gp.GetKind() != paymentsv1.PaymentKind_PAYMENT_KIND_INBOUND || gp.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED ||
			gp.GetCounterpartyNameMasked() != "L*** S*** S***" || !strings.Contains(gp.GetCreditorIbanMasked(), "****") ||
			gp.GetReference() != inRef || gp.GetCounterpartyAgentBic() != otherBIC {
			t.Fatalf("%v", gp)
		}
		// Another customer does not.
		other, _ := e.customer(t, true, 0)
		_, err = e.client.GetPayment(asCustomer(other), &paymentsv1.GetPaymentRequest{PaymentId: p.ID.String()})
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYMENT_NOT_FOUND)
	})

	t.Run("unknown IBAN: returned to the rail with pacs.004 AC01, nothing posted", func(t *testing.T) {
		unknown, err := iban.New("AE", iban.MizanBankCode, "0000009999999999")
		if err != nil {
			t.Fatal(err)
		}
		pos := e.mizanPosition()
		ct := e.inbound(t, unknown.Electronic(), clearSender, 50_00)
		e.sendViaRail(t, ct)
		p := e.waitUETR(t, ct.UETR, store.StateRejected)
		if p.Reason.String != "account_not_found" || p.LedgerTxnID.Valid || p.CustomerID.Valid {
			t.Fatalf("%+v", p)
		}
		if e.postings(t, p.ID.String()) != 0 {
			t.Fatal("a returned payment was posted")
		}
		deadline := time.Now().Add(10 * time.Second)
		for !e.inboundReturn(t, p.ID).SentAt.Valid {
			if time.Now().After(deadline) {
				t.Fatal("pacs.004 not recorded as sent")
			}
			time.Sleep(50 * time.Millisecond)
		}
		r := e.inboundReturn(t, p.ID)
		if r.ReasonCode != "AC01" {
			t.Fatalf("%+v", r)
		}
		// The rail booked the return: the money went back to the other bank.
		x, ok := e.rail.rail.Transfer(ct.UETR)
		if !ok || x.Returned != 50_00 || x.ReturnReason != "AC01" || e.mizanPosition() != pos {
			t.Fatalf("rail %+v position %d", x, e.mizanPosition()-pos)
		}
		// Redelivered: still one record, the pacs.004 not sent again.
		body, _ := iso20022.BuildCreditTransfer(ct)
		if code, b := e.deliver(t, "pacs.008", body); code != 200 || b != "returned" {
			t.Fatalf("%d %s", code, b)
		}
		if e.countByUETR(t, ct.UETR) != 1 {
			t.Fatal("second record")
		}
	})

	t.Run("sanctions match: returned with RR04, nothing posted", func(t *testing.T) {
		_, acct := e.customer(t, true, 0)
		ct := e.inbound(t, e.ibanOf(t, acct), listedSender, 75_00)
		e.sendViaRail(t, ct)
		p := e.waitUETR(t, ct.UETR, store.StateRejected)
		if p.Reason.String != "sanctions_match" ||
			p.ScreeningStatus.PaymentsScreeningStatus != sqlcgen.PaymentsScreeningStatusConfirmedMatch || p.LedgerTxnID.Valid {
			t.Fatalf("%+v", p)
		}
		if e.balance(t, acct) != 0 || e.postings(t, p.ID.String()) != 0 {
			t.Fatal("the customer was credited")
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if x, _ := e.rail.rail.Transfer(ct.UETR); x.Returned == 75_00 && x.ReturnReason == "RR04" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the rail did not see the return")
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	t.Run("potential match: held in suspense, customer not credited", func(t *testing.T) {
		_, acct := e.customer(t, true, 0)
		ct := e.inbound(t, e.ibanOf(t, acct), potentialSender, 120_00)
		e.sendViaRail(t, ct)
		p := e.waitUETR(t, ct.UETR, store.StateHeld)
		if p.ScreeningStatus.PaymentsScreeningStatus != sqlcgen.PaymentsScreeningStatusPotentialMatch ||
			!p.LedgerSuspenseTxnID.Valid || p.LedgerTxnID.Valid || uuid.UUID(p.CreditorAccountID.Bytes) != acct {
			t.Fatalf("%+v", p)
		}
		if e.balance(t, acct) != 0 || e.ledgerTxns(t, p.ID.String(), "suspense") != 1 {
			t.Fatal("want the money in suspense, not with the customer")
		}
		// Recovery leaves it for compliance.
		e.recoverNow(t)
		if q := e.get(t, p.ID.String()); q.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_HELD ||
			q.GetLedgerSuspenseTransactionId() == "" {
			t.Fatalf("%v", q)
		}
		if _, ok := e.rail.rail.Transfer(ct.UETR); !ok {
			t.Fatal("no rail record")
		}
		if x, _ := e.rail.rail.Transfer(ct.UETR); x.Returned != 0 {
			t.Fatal("returned")
		}
	})

	t.Run("closed customer and other currency: returned AC04 and CURR", func(t *testing.T) {
		cid, acct := e.customer(t, true, 0)
		err := pgx.BeginFunc(ctx, e.cdb.Super, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT set_config('mizan.service', 'customers', true), set_config('mizan.actor', 'system:test', true)`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE customers.customers SET status = 'closed' WHERE id = $1`, cid)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		ct := e.inbound(t, e.ibanOf(t, acct), clearSender, 10_00)
		if res, err := e.svc.ApplyCreditTransfer(ctx, ct); err != nil || res != InboundReturned {
			t.Fatalf("%s %v", res, err)
		}
		p := e.waitUETR(t, ct.UETR, store.StateRejected)
		if p.Reason.String != "account_closed" || e.inboundReturn(t, p.ID).ReasonCode != "AC04" {
			t.Fatalf("%+v", p)
		}

		_, acct2 := e.customer(t, true, 0)
		ct = e.inbound(t, e.ibanOf(t, acct2), clearSender, 10_00)
		ct.Amount.Currency = "USD"
		if res, err := e.svc.ApplyCreditTransfer(ctx, ct); err != nil || res != InboundReturned {
			t.Fatalf("%s %v", res, err)
		}
		p = e.waitUETR(t, ct.UETR, store.StateRejected)
		if p.Reason.String != "currency_mismatch" || e.inboundReturn(t, p.ID).ReasonCode != "CURR" {
			t.Fatalf("%+v", p)
		}
	})

	t.Run("not addressed to Mizan or unreadable: 400, nothing recorded", func(t *testing.T) {
		_, acct := e.customer(t, true, 0)
		ct := e.inbound(t, e.ibanOf(t, acct), clearSender, 10_00)
		ct.Creditor.AgentBIC = otherBIC
		body, _ := iso20022.BuildCreditTransfer(ct)
		if code, _ := e.deliver(t, "pacs.008", body); code != 400 {
			t.Fatalf("answered %d", code)
		}
		if code, _ := e.deliver(t, "pacs.008", []byte("<nope/>")); code != 400 {
			t.Fatalf("answered %d", code)
		}
		if e.countByUETR(t, ct.UETR) != 0 {
			t.Fatal("recorded")
		}
	})

	t.Run("stored while the account lookup is down; recovery credits it once", func(t *testing.T) {
		_, acct := e.customer(t, true, 0)
		e.lookupDown.Store(true)
		ct := e.inbound(t, e.ibanOf(t, acct), clearSender, 40_00)
		res, err := e.svc.ApplyCreditTransfer(ctx, ct)
		e.lookupDown.Store(false)
		if err != nil || res != InboundStored {
			t.Fatalf("%s %v", res, err)
		}
		p := e.waitUETR(t, ct.UETR, store.StateCreated)
		if p.ScreeningStatus.Valid || e.balance(t, acct) != 0 {
			t.Fatal("decided while the lookup was down")
		}
		e.recoverNow(t)
		e.waitUETR(t, ct.UETR, store.StateSettled)
		e.recoverNow(t)
		if e.balance(t, acct) != 40_00 || e.postings(t, p.ID.String()) != 1 {
			t.Fatal("want one credit")
		}
	})

	t.Run("a pacs.004 the rail did not answer is sent by recovery, once", func(t *testing.T) {
		unknown, _ := iban.New("AE", iban.MizanBankCode, "0000009999999998")
		ct := e.inbound(t, unknown.Electronic(), clearSender, 20_00)
		e.returnsDown.Store(true)
		e.sendViaRail(t, ct)
		p := e.waitUETR(t, ct.UETR, store.StateRejected)
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(e.logs.String(), "pacs.004 not answered"); {
			if time.Now().After(deadline) {
				t.Fatal("the callback did not try the pacs.004")
			}
			time.Sleep(20 * time.Millisecond)
		}
		e.returnsDown.Store(false)
		if r := e.inboundReturn(t, p.ID); r.SentAt.Valid {
			t.Fatal("sent while the rail was down")
		}
		if x, _ := e.rail.rail.Transfer(ct.UETR); x.Returned != 0 {
			t.Fatal("the rail has a return already")
		}
		e.recoverNow(t)
		if !e.inboundReturn(t, p.ID).SentAt.Valid {
			t.Fatal("recovery did not send the pacs.004")
		}
		if x, _ := e.rail.rail.Transfer(ct.UETR); x.Returned != 20_00 || x.ReturnReason != "AC01" {
			t.Fatalf("rail %+v", x)
		}
		e.recoverNow(t) // nothing left to send
		if x, _ := e.rail.rail.Transfer(ct.UETR); x.Returned != 20_00 {
			t.Fatalf("rail %+v", x)
		}
	})
}

// flakyResolver fails every lookup while down is set, as an unreachable
// customers service would.
type flakyResolver struct {
	AccountResolver
	down *atomic.Bool
}

func (f flakyResolver) ResolveAccount(ctx context.Context, actor, ib string) (ResolvedAccount, error) {
	if f.down.Load() {
		return ResolvedAccount{}, errors.New("customers service unavailable")
	}
	return f.AccountResolver.ResolveAccount(ctx, actor, ib)
}

// toggleRail loses every pacs.004 submission while down is set.
type toggleRail struct {
	Rail
	down *atomic.Bool
}

func (r toggleRail) SubmitReturn(ctx context.Context, b []byte) (railclient.Outcome, int, error) {
	if r.down.Load() {
		return railclient.Unknown, 0, errors.New("rail unreachable")
	}
	return r.Rail.SubmitReturn(ctx, b)
}

func TestReturnsOfOutboundPayments(t *testing.T) {
	e := newOutboundEnv(t)
	ctx := context.Background()
	settled := func(t *testing.T, fund, amount int64) (uuid.UUID, *paymentsv1.Payment) {
		t.Helper()
		cid, acct := e.customer(t, true, fund)
		payee := e.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("ret-"+uuid.NewString(), cid, acct, payee, amount))
		if err != nil {
			t.Fatal(err)
		}
		return acct, e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
	}
	// returnAsOtherBank has the other bank return the transfer through the
	// rail, which books it and delivers the pacs.004 to payments.
	returnAsOtherBank := func(t *testing.T, p *paymentsv1.Payment, amount int64) []byte {
		t.Helper()
		body, err := iso20022.BuildPaymentReturn(iso20022.PaymentReturn{MessageID: "FKRET" + p.GetEndToEndId()[:20],
			CreatedAt: time.Now().UTC().Truncate(time.Second), SettlementMethod: iso20022.SettleCLRG,
			OriginalEndToEndID: p.GetEndToEndId(), OriginalUETR: p.GetUetr(),
			Amount: iso20022.Amount{Minor: amount, Currency: "AED"}, ReasonCode: "AC04"})
		if err != nil {
			t.Fatal(err)
		}
		o, code, err := e.rail.other.SubmitReturn(ctx, body)
		if o != railclient.Accepted {
			t.Fatalf("rail refused the return: %d %v", code, err)
		}
		return body
	}

	t.Run("settled outbound returned: customer credited back once", func(t *testing.T) {
		acct, p := settled(t, 1000_00, 400_00)
		pos := e.mizanPosition()
		body := returnAsOtherBank(t, p, 400_00)
		got := e.waitState(t, p.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_RETURNED)
		if got.GetLedgerTransactionId() == "" {
			t.Fatalf("%v", got)
		}
		if e.balance(t, acct) != 1000_00 || e.mizanPosition() != pos+400_00 {
			t.Fatalf("balance %d position %d", e.balance(t, acct), e.mizanPosition()-pos)
		}
		ret, err := e.store.GetLiveReturn(ctx, db.Identity{Service: "payments", Actor: "system:test"}, uuid.MustParse(p.GetId()))
		if err != nil || ret.State != store.StateSettled || ret.ReturnReasonCode.String != "AC04" ||
			uuid.UUID(ret.CreditorAccountID.Bytes) != acct {
			t.Fatalf("%+v %v", ret, err)
		}
		// Delivered again, and eight at once: posted once.
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if code, b := e.deliver(t, "pacs.004", body); code != 200 || b != "duplicate" {
					t.Errorf("%d %s", code, b)
				}
			}()
		}
		wg.Wait()
		if e.postings(t, ret.ID.String()) != 1 || e.balance(t, acct) != 1000_00 {
			t.Fatal("returned more than once")
		}
		g, err := e.client.GetPayment(callAs(Console, "user:staff1", ""), &paymentsv1.GetPaymentRequest{PaymentId: ret.ID.String()})
		if err != nil || g.GetPayment().GetKind() != paymentsv1.PaymentKind_PAYMENT_KIND_RETURN ||
			g.GetPayment().GetOriginalPaymentId() != p.GetId() || g.GetPayment().GetReturnReasonCode() != "AC04" {
			t.Fatalf("%v %v", g, err)
		}
	})

	t.Run("return for an unknown or unsettled UETR: incident, nothing applied", func(t *testing.T) {
		u, _ := iso20022.NewUETR()
		res, err := e.svc.ApplyPaymentReturn(ctx, iso20022.PaymentReturn{OriginalUETR: u, OriginalEndToEndID: "x",
			Amount: iso20022.Amount{Minor: 1, Currency: "AED"}, ReasonCode: "AC04"})
		if err != nil || res != ReturnIncident {
			t.Fatalf("%s %v", res, err)
		}
		if !strings.Contains(e.logs.String(), `"incident":"return_unknown_uetr"`) {
			t.Fatal("incident not logged")
		}
		// An outbound payment the rail rejected (voided) cannot be returned.
		cid, acct := e.customer(t, true, 100_00)
		payee := e.payee(t, cid, sqlcgen.PaymentsScreeningStatusClear)
		e.rule(t, rail.Rule{Mode: rail.ModeFail, Code: "AC04"})
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("ret-voided", cid, acct, payee, 10_00))
		if err != nil {
			t.Fatal(err)
		}
		v := e.waitState(t, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_VOIDED)
		res, err = e.svc.ApplyPaymentReturn(ctx, iso20022.PaymentReturn{OriginalUETR: v.GetUetr(), OriginalEndToEndID: v.GetEndToEndId(),
			Amount: iso20022.Amount{Minor: 10_00, Currency: "AED"}, ReasonCode: "AC04"})
		if err != nil || res != ReturnIncident || !strings.Contains(e.logs.String(), `"incident":"return_for_unsettled_payment"`) {
			t.Fatalf("%s %v", res, err)
		}
		if e.balance(t, acct) != 100_00 {
			t.Fatal("credited")
		}
		// More than was paid: incident.
		_, p := settled(t, 100_00, 30_00)
		res, err = e.svc.ApplyPaymentReturn(ctx, iso20022.PaymentReturn{OriginalUETR: p.GetUetr(), OriginalEndToEndID: p.GetEndToEndId(),
			Amount: iso20022.Amount{Minor: 31_00, Currency: "AED"}, ReasonCode: "AC04"})
		if err != nil || res != ReturnIncident {
			t.Fatalf("%s %v", res, err)
		}
	})
}

func TestInboundLogsHaveNoPersonalData(t *testing.T) {
	e := newOutboundEnv(t)
	_, acct := e.customer(t, true, 0)
	creditor := e.ibanOf(t, acct)
	var ibans []string
	for _, sender := range []string{clearSender, listedSender, potentialSender} {
		ct := e.inbound(t, creditor, sender, 10_00)
		ibans = append(ibans, ct.Debtor.IBAN)
		e.sendViaRail(t, ct)
		e.waitUETR(t, ct.UETR, map[string]store.PaymentState{clearSender: store.StateSettled,
			listedSender: store.StateRejected, potentialSender: store.StateHeld}[sender])
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "inbound payment credited") {
		t.Fatal("no inbound logs captured")
	}
	for _, secret := range append(ibans, creditor, clearSender, "Sendername", listedSender, "Tarvekh", "Belqadir",
		inRef, "Rent December", "Mariam", "Testcustomer") {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain %q", secret)
		}
	}
}
