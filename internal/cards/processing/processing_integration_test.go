package processing_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cardnet"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/cardstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/processing"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	ledgersvc "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	ledgerstore "github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// crashLedger wraps the real ledger client. When armed for an op, the next
// call of that op reaches the ledger and then fails as if the reply were
// lost (or the process died right after).
type crashLedger struct {
	*ledgerclient.Client
	mu    sync.Mutex
	armed map[string]int
}

func (c *crashLedger) arm(op string) {
	c.mu.Lock()
	c.armed[op]++
	c.mu.Unlock()
}

func (c *crashLedger) crash(op string, id uuid.UUID, err error) (uuid.UUID, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil && c.armed[op] > 0 {
		c.armed[op]--
		return uuid.Nil, status.Error(codes.Unavailable, "injected: reply lost after the ledger applied it")
	}
	return id, err
}

func (c *crashLedger) CreateHold(ctx context.Context, m ledgerclient.Movement) (uuid.UUID, error) {
	id, err := c.Client.CreateHold(ctx, m)
	return c.crash("hold", id, err)
}

func (c *crashLedger) SettleHold(ctx context.Context, m ledgerclient.Movement) (uuid.UUID, error) {
	id, err := c.Client.SettleHold(ctx, m)
	return c.crash("settle", id, err)
}

type env struct {
	ldb        ledgertest.DB
	cdb        cardstest.DB
	ledger     ledgerv1.LedgerServiceClient
	eng        *processing.Engine
	net        *cardnet.Network
	crash      *crashLedger
	ca         *mtlstest.CA
	issuerAddr string
	cbURL      string
	logs       *syncBuffer
	settleAcct string
	aani       string
	n          atomic.Int64
	pans       []string
	mu         sync.Mutex
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	e := &env{ldb: ledgertest.New(t), logs: &syncBuffer{}}
	bao := cardstest.StartOpenBao(t)
	e.cdb = cardstest.NewDB(t)
	quiet := slog.New(slog.DiscardHandler)
	log := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	lsrv := ledgersvc.NewGRPCServer(ledgersvc.New(ledgerstore.New(e.ldb.App), ledgersvc.MetadataIdentity{}, quiet),
		ledgersvc.ServerOptions{Policy: ledgersvc.LedgerPolicy(), Caller: ledgersvc.MetadataService, Logger: quiet})
	lln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = lsrv.Serve(lln) }()
	t.Cleanup(func() { lsrv.Stop(ctx) })
	conn, err := grpc.NewClient(lln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	e.ledger = ledgerv1.NewLedgerServiceClient(conn)
	e.crash = &crashLedger{Client: ledgerclient.New(e.ledger, ""), armed: map[string]int{}}

	var suspense string
	for code, dst := range map[string]*string{"settlement:cards:AED": &e.settleAcct, "suspense:AED": &suspense, "settlement:aani:AED": &e.aani} {
		if err := e.ldb.Owner.QueryRow(ctx, "SELECT id::text FROM ledger.accounts WHERE code = $1", code).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}

	st, err := store.New(e.cdb.App)
	if err != nil {
		t.Fatal(err)
	}
	tr := bao.TokenizerTransit(t)
	tokStore, err := tokens.NewPostgres(e.cdb.App, "cards")
	if err != nil {
		t.Fatal(err)
	}
	vault, err := tokens.NewTokenizer(tr, tr, tokStore, tokens.Config{Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	e.eng, err = processing.New(st, vault, e.crash, processing.Config{
		SettlementAccount: uuid.MustParse(e.settleAcct), SuspenseAccount: uuid.MustParse(suspense), Logger: log,
	})
	if err != nil {
		t.Fatal(err)
	}

	e.ca = mtlstest.NewCA(t, "mizan-test-ca")
	scfg, err := mtls.ServerConfig(e.ca.Issue("cards"))
	if err != nil {
		t.Fatal(err)
	}
	iln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := processing.NewListener(e.eng, scfg, 30*time.Second)
	go func() { _ = listener.Serve(iln) }()
	t.Cleanup(func() { _ = listener.Close() })
	e.issuerAddr = iln.Addr().String()
	cb := httptest.NewUnstartedServer(e.eng.ChargebackHandler())
	cb.TLS = scfg
	cb.StartTLS()
	t.Cleanup(cb.Close)
	e.cbURL = cb.URL

	e.net, err = cardnet.New(cardnet.Config{IssuerAddr: e.issuerAddr, NotifyURL: e.cbURL, TLS: e.ca.Issue("simulators"),
		Seed: 7, Timeout: 30 * time.Second, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.net.Close)
	return e
}

func prove() context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "x-mizan-service", "prove", "x-mizan-actor", "system:test")
}

func luhnOK(s string) bool {
	sum, dbl := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		d := int(s[i] - '0')
		if dbl {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		dbl = !dbl
	}
	return sum%10 == 0
}

// pan makes a distinctive test number: 400000, 731958, then n.
func (e *env) pan(n int64) string {
	body := fmt.Sprintf("400000731958%03d", n)
	for d := 0; d <= 9; d++ {
		if s := body + string(rune('0'+d)); luhnOK(s) {
			e.mu.Lock()
			e.pans = append(e.pans, s)
			e.mu.Unlock()
			return s
		}
	}
	panic("unreachable")
}

// customer opens a customer account in the ledger and funds it.
func (e *env) customer(t *testing.T, fund int64) (uuid.UUID, uuid.UUID) {
	t.Helper()
	cid := uuid.New()
	a, err := e.ledger.OpenAccount(prove(), &ledgerv1.OpenAccountRequest{Code: "cust:" + cid.String() + ":AED",
		Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER,
		Currency: "AED", CustomerId: cid.String(), BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS})
	if err != nil {
		t.Fatal(err)
	}
	if fund > 0 {
		pay := metadata.AppendToOutgoingContext(context.Background(), "x-mizan-service", "payments", "x-mizan-actor", "system:test")
		if _, err := e.ledger.Post(pay, &ledgerv1.PostRequest{IdempotencyKey: "fund-" + uuid.NewString(), Code: "payment_in",
			Entries: []*ledgerv1.Entry{
				{AccountId: e.aani, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: fund, Currency: "AED"},
				{AccountId: a.GetId(), Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: fund, Currency: "AED"},
			}}); err != nil {
			t.Fatal(err)
		}
	}
	return cid, uuid.MustParse(a.GetId())
}

// card issues a card for the customer and loads it in the network's vault;
// it returns the network's handle for it.
func (e *env) card(t *testing.T, cid, acct uuid.UUID) (string, string) {
	t.Helper()
	n := e.n.Add(1)
	p := e.pan(n)
	if _, err := e.eng.Issue(context.Background(), iso8583.PAN(p), "2912", cid, acct); err != nil {
		t.Fatal(err)
	}
	h := fmt.Sprintf("net-%d", n)
	if _, err := e.net.AddCard(h, p, "2912"); err != nil {
		t.Fatal(err)
	}
	return h, p
}

type bal struct{ posted, pending, available int64 }

func (e *env) bal(t *testing.T, acct uuid.UUID) bal {
	t.Helper()
	a, err := e.ledger.GetAccount(prove(), &ledgerv1.GetAccountRequest{AccountId: acct.String()})
	if err != nil {
		t.Fatal(err)
	}
	return bal{a.GetPostedBalanceMinor(), a.GetPendingBalanceMinor(), a.GetAvailableBalanceMinor()}
}

func (e *env) wantBal(t *testing.T, acct uuid.UUID, want bal) {
	t.Helper()
	if got := e.bal(t, acct); got != want {
		t.Fatalf("balances %+v, want %+v", got, want)
	}
}

func (e *env) authorise(t *testing.T, handle string, amount int64) cardnet.AuthView {
	t.Helper()
	return e.authoriseWith(t, cardnet.AuthoriseRequest{Token: handle, Merchant: cardnet.Merchant{ID: "MERCHANT0001"}, Amount: amount})
}

func (e *env) authoriseWith(t *testing.T, r cardnet.AuthoriseRequest) cardnet.AuthView {
	t.Helper()
	v, err := e.net.Authorise(context.Background(), r)
	if err != nil {
		t.Fatalf("authorise: %v", err)
	}
	return v
}

func must(t *testing.T) func(cardnet.AuthView, error) cardnet.AuthView {
	return func(v cardnet.AuthView, err error) cardnet.AuthView {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func (e *env) rule(t *testing.T, r cardnet.Rule) {
	t.Helper()
	if _, err := e.net.AddRule(r); err != nil {
		t.Fatal(err)
	}
}

// ours is Mizan's record of a network authorisation.
type ours struct {
	state                                  string
	captured, reversed, refunded, disputed int64
	holdOpen                               int64
	standIn                                bool
	flags                                  []string
}

func (e *env) ours(t *testing.T, v cardnet.AuthView) ours {
	t.Helper()
	var o ours
	if err := e.cdb.Super.QueryRow(context.Background(), `SELECT state, captured_minor, reversed_minor, refunded_minor,
		charged_back_minor, hold_open_minor, stand_in, flags FROM cards.authorisations WHERE stan = $1 AND rrn = $2`,
		v.STAN, v.RRN).Scan(&o.state, &o.captured, &o.reversed, &o.refunded, &o.disputed, &o.holdOpen, &o.standIn, &o.flags); err != nil {
		t.Fatalf("authorisation %s/%s: %v", v.STAN, v.RRN, err)
	}
	return o
}

func hasFlag(o ours, f string) bool {
	for _, x := range o.flags {
		if x == f {
			return true
		}
	}
	return false
}

// ledgerTxns counts ledger transactions whose key starts with prefix.
func (e *env) ledgerTxns(t *testing.T, ref string) int {
	t.Helper()
	var n int
	if err := e.ldb.Owner.QueryRow(context.Background(), "SELECT count(*) FROM ledger.transactions WHERE external_ref = $1", ref).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) authID(t *testing.T, v cardnet.AuthView) string {
	t.Helper()
	var id string
	if err := e.cdb.Super.QueryRow(context.Background(), "SELECT id::text FROM cards.authorisations WHERE stan = $1 AND rrn = $2",
		v.STAN, v.RRN).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestCardProcessing(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	e := newEnv(t)
	ctx := context.Background()

	t.Run("authorise, two partial captures, reverse the rest, refund, chargeback", func(t *testing.T) {
		cid, acct := e.customer(t, 1000_00)
		h, _ := e.card(t, cid, acct)
		v := e.authorise(t, h, 300_00)
		if v.State != cardnet.StateApproved || v.ResponseCode != "00" || len(v.AuthCode) != 6 {
			t.Fatalf("authorisation %+v", v)
		}
		e.wantBal(t, acct, bal{1000_00, 300_00, 700_00})
		must(t)(e.net.Capture(ctx, v.ID, 100_00))
		e.wantBal(t, acct, bal{900_00, 200_00, 700_00})
		must(t)(e.net.Capture(ctx, v.ID, 50_00))
		e.wantBal(t, acct, bal{850_00, 150_00, 700_00})
		if r := must(t)(e.net.Reverse(ctx, v.ID, 0)); r.Reversed != 150_00 {
			t.Fatalf("network view after reversal %+v", r)
		}
		e.wantBal(t, acct, bal{850_00, 0, 850_00})
		if r := must(t)(e.net.Refund(ctx, v.ID, 30_00)); r.Refunded != 30_00 {
			t.Fatalf("refund not approved: %+v", r)
		}
		e.wantBal(t, acct, bal{880_00, 0, 880_00})
		if r := must(t)(e.net.Chargeback(ctx, v.ID, 40_00, "not_as_described")); r.ChargedBack != 40_00 {
			t.Fatalf("chargeback %+v", r)
		}
		e.wantBal(t, acct, bal{920_00, 0, 920_00})
		o := e.ours(t, v)
		if o.state != "approved" || o.captured != 150_00 || o.reversed != 150_00 || o.refunded != 30_00 || o.disputed != 40_00 || o.holdOpen != 0 {
			t.Fatalf("ours %+v", o)
		}
		var cbState string
		var credited int64
		if err := e.cdb.Super.QueryRow(ctx, "SELECT state, credited_minor FROM cards.disputes WHERE auth_id = $1",
			uuid.MustParse(e.authID(t, v))).Scan(&cbState, &credited); err != nil || cbState != "credited" || credited != 40_00 {
			t.Fatalf("dispute %s %d %v", cbState, credited, err)
		}
	})

	t.Run("an unknown card is declined 14", func(t *testing.T) {
		if _, err := e.net.AddCard("stranger", e.pan(900), "2912"); err != nil {
			t.Fatal(err)
		}
		v := e.authorise(t, "stranger", 10_00)
		if v.State != cardnet.StateDeclined || v.ResponseCode != iso8583.RespInvalidCard {
			t.Fatalf("%+v", v)
		}
	})

	t.Run("insufficient funds is declined 51 and holds nothing", func(t *testing.T) {
		cid, acct := e.customer(t, 10_00)
		h, _ := e.card(t, cid, acct)
		v := e.authorise(t, h, 50_00)
		if v.State != cardnet.StateDeclined || v.ResponseCode != iso8583.RespInsufficientFunds {
			t.Fatalf("%+v", v)
		}
		e.wantBal(t, acct, bal{10_00, 0, 10_00})
	})

	t.Run("a wrong expiry is declined 54, a frozen account 05", func(t *testing.T) {
		cid, acct := e.customer(t, 100_00)
		_, p := e.card(t, cid, acct)
		if _, err := e.net.AddCard("wrong-expiry", p, "2811"); err != nil {
			t.Fatal(err)
		}
		if v := e.authorise(t, "wrong-expiry", 10_00); v.ResponseCode != iso8583.RespExpiredCard {
			t.Fatalf("%+v", v)
		}
		cid2, acct2 := e.customer(t, 100_00)
		h2, _ := e.card(t, cid2, acct2)
		if _, err := e.ledger.RequestAccountChange(prove(), &ledgerv1.RequestAccountChangeRequest{AccountId: acct2.String(),
			NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_FRAUD}); err != nil {
			t.Fatal(err)
		}
		if v := e.authorise(t, h2, 10_00); v.ResponseCode != iso8583.RespDoNotHonour {
			t.Fatalf("%+v", v)
		}
	})

	t.Run("duplicate_auth is answered identically and holds once", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		before := e.net.Stats().Counters
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeDuplicateAuth, Token: h, Count: 1})
		v := e.authorise(t, h, 100_00)
		after := e.net.Stats().Counters
		if v.State != cardnet.StateApproved || after.DuplicateMismatch != before.DuplicateMismatch ||
			after.Messages["0110 received"] != before.Messages["0110 received"]+2 {
			t.Fatalf("view %+v; counters %+v", v, after)
		}
		e.wantBal(t, acct, bal{500_00, 100_00, 400_00})
		if n := e.ledgerTxns(t, e.authID(t, v)); n != 1 {
			t.Fatalf("%d ledger transactions for the authorisation, want 1", n)
		}
	})

	t.Run("duplicate_capture is applied once", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		v := e.authorise(t, h, 100_00)
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeDuplicateCapture, Token: h, Count: 1})
		must(t)(e.net.Capture(ctx, v.ID, 40_00))
		e.wantBal(t, acct, bal{460_00, 60_00, 400_00})
		if o := e.ours(t, v); o.captured != 40_00 || o.holdOpen != 60_00 {
			t.Fatalf("ours %+v", o)
		}
	})

	t.Run("capture_before_auth is applied once the authorisation arrives", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeCaptureBeforeAuth, Token: h, Count: 1})
		v := e.authorise(t, h, 80_00)
		if v.State != cardnet.StateDeferred {
			t.Fatalf("%+v", v)
		}
		must(t)(e.net.Capture(ctx, v.ID, 30_00))
		e.wantBal(t, acct, bal{500_00, 0, 500_00})
		r := must(t)(e.net.Release(ctx, v.ID))
		if r.State != cardnet.StateApproved {
			t.Fatalf("%+v", r)
		}
		e.wantBal(t, acct, bal{470_00, 50_00, 420_00})
		if o := e.ours(t, v); o.captured != 30_00 || !hasFlag(o, "capture_before_authorisation") {
			t.Fatalf("ours %+v", o)
		}
	})

	t.Run("reversal_races_capture, reversal first", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		v := e.authorise(t, h, 100_00)
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeReversalRacesCapture, Token: h, Count: 1, Order: cardnet.OrderReversalFirst})
		must(t)(e.net.Capture(ctx, v.ID, 40_00))
		// The hold is released; the capture is honoured from the balance.
		e.wantBal(t, acct, bal{460_00, 0, 460_00})
		if o := e.ours(t, v); o.captured != 40_00 || o.reversed != 100_00 || !hasFlag(o, "capture_without_hold") {
			t.Fatalf("ours %+v", o)
		}
	})

	t.Run("reversal_races_capture, capture first", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		v := e.authorise(t, h, 100_00)
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeReversalRacesCapture, Token: h, Count: 1, Order: cardnet.OrderCaptureFirst})
		must(t)(e.net.Capture(ctx, v.ID, 40_00))
		e.wantBal(t, acct, bal{460_00, 0, 460_00})
		if o := e.ours(t, v); o.captured != 40_00 || o.reversed != 60_00 || len(o.flags) != 0 {
			t.Fatalf("ours %+v", o)
		}
	})

	t.Run("chargeback_after_refund credits nothing twice", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		v := e.authorise(t, h, 100_00)
		must(t)(e.net.Capture(ctx, v.ID, 100_00))
		must(t)(e.net.Refund(ctx, v.ID, 100_00))
		e.wantBal(t, acct, bal{500_00, 0, 500_00})
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeChargebackAfterRefund, Token: h, Count: 1})
		must(t)(e.net.Chargeback(ctx, v.ID, 100_00, "credit_not_processed"))
		e.wantBal(t, acct, bal{500_00, 0, 500_00})
		if o := e.ours(t, v); o.disputed != 0 || !hasFlag(o, "chargeback_over_refundable") {
			t.Fatalf("ours %+v", o)
		}
	})

	t.Run("a repeated chargeback notice is idempotent; a changed one is refused", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		v := e.authorise(t, h, 100_00)
		must(t)(e.net.Capture(ctx, v.ID, 100_00))
		n := cardnet.ChargebackNotice{ChargebackID: "cb-repeat-1", Reason: "fraud", Amount: 60_00, Currency: "784",
			OriginalMTI: "0100", OriginalSTAN: v.STAN, OriginalRRN: v.RRN, AuthCode: v.AuthCode, MerchantID: v.MerchantID,
			PANMasked: v.PANMasked, BusinessDate: "2026-12-21"}
		for i := 0; i < 2; i++ {
			d, err := e.eng.Chargeback(ctx, n)
			if err != nil || d.CreditedMinor != 60_00 || d.State != "credited" {
				t.Fatalf("attempt %d: %+v %v", i, d, err)
			}
		}
		e.wantBal(t, acct, bal{460_00, 0, 460_00})
		n.Amount = 70_00
		if _, err := e.eng.Chargeback(ctx, n); err == nil || !strings.Contains(err.Error(), "reused") {
			t.Fatalf("changed notice: %v", err)
		}
	})

	t.Run("issuer_timeout: stand-in approval matches one hold", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		if err := e.net.SetSettings(cardnet.Settings{TimeoutMS: 30000, StandInLimit: 500_00}); err != nil {
			t.Fatal(err)
		}
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeIssuerTimeout, Token: h, Count: 1})
		v := e.authorise(t, h, 70_00)
		if !v.StandIn || v.State != cardnet.StateApproved {
			t.Fatalf("%+v", v)
		}
		e.wantBal(t, acct, bal{500_00, 70_00, 430_00})
		if o := e.ours(t, v); o.state != "approved" || !o.standIn {
			t.Fatalf("ours %+v", o)
		}
		must(t)(e.net.Capture(ctx, v.ID, 70_00))
		e.wantBal(t, acct, bal{430_00, 0, 430_00})
	})

	t.Run("issuer_timeout with reverse_on_timeout releases the hold", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		if err := e.net.SetSettings(cardnet.Settings{TimeoutMS: 30000, StandInLimit: 500_00, ReverseOnTimeout: true}); err != nil {
			t.Fatal(err)
		}
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeIssuerTimeout, Token: h, Count: 1})
		v := e.authorise(t, h, 70_00)
		if v.State != cardnet.StateReversed {
			t.Fatalf("%+v", v)
		}
		e.wantBal(t, acct, bal{500_00, 0, 500_00})
	})

	t.Run("stand-in over Mizan's decision is posted anyway and flagged", func(t *testing.T) {
		cid, acct := e.customer(t, 10_00)
		h, _ := e.card(t, cid, acct)
		if err := e.net.SetSettings(cardnet.Settings{TimeoutMS: 30000, StandInLimit: 500_00}); err != nil {
			t.Fatal(err)
		}
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeIssuerTimeout, Token: h, Count: 1})
		v := e.authorise(t, h, 50_00)
		if v.State != cardnet.StateApproved || !v.StandIn {
			t.Fatalf("%+v", v)
		}
		o := e.ours(t, v)
		if o.state != "approved" || !hasFlag(o, "stand_in_over_issuer_decision") || !hasFlag(o, "stand_in_without_hold") {
			t.Fatalf("ours %+v", o)
		}
		must(t)(e.net.Capture(ctx, v.ID, 50_00))
		e.wantBal(t, acct, bal{10_00, 0, 10_00}) // the customer could not cover it: suspense did
		if o := e.ours(t, v); !hasFlag(o, "capture_unrecovered") || o.captured != 50_00 {
			t.Fatalf("ours %+v", o)
		}
		if err := e.net.SetSettings(cardnet.Settings{TimeoutMS: 30000}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("crash after the ledger settled: the retry settles once", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		v := e.authorise(t, h, 100_00)
		e.crash.arm("settle")
		must(t)(e.net.Capture(ctx, v.ID, 40_00))
		// The ledger settled (and released the rest); the re-hold was not
		// sent and the message is pending.
		e.wantBal(t, acct, bal{460_00, 0, 460_00})
		var state string
		if err := e.cdb.Super.QueryRow(ctx, "SELECT state FROM cards.messages WHERE mti = '0220' AND auth_id = $1",
			uuid.MustParse(e.authID(t, v))).Scan(&state); err != nil || state != "pending" {
			t.Fatalf("capture message %s %v", state, err)
		}
		if n, err := e.eng.Recover(ctx, 0); err != nil || n != 1 {
			t.Fatalf("recover: %d %v", n, err)
		}
		e.wantBal(t, acct, bal{460_00, 60_00, 400_00})
		// Hold, settle, re-hold: three ledger transactions, not four.
		if n := e.ledgerTxns(t, e.authID(t, v)); n != 3 {
			t.Fatalf("%d ledger transactions, want 3", n)
		}
		must(t)(e.net.Reverse(ctx, v.ID, 0))
		e.wantBal(t, acct, bal{460_00, 0, 460_00})
	})

	t.Run("hold outcome unknown: declined 96 and the hold undone", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		e.crash.arm("hold")
		v := e.authorise(t, h, 100_00)
		if v.State != cardnet.StateDeclined || v.ResponseCode != iso8583.RespSystemError {
			t.Fatalf("%+v", v)
		}
		e.wantBal(t, acct, bal{500_00, 100_00, 400_00}) // the hold the ledger made
		if _, err := e.eng.Recover(ctx, 0); err != nil {
			t.Fatal(err)
		}
		e.wantBal(t, acct, bal{500_00, 0, 500_00})
		if o := e.ours(t, v); o.state != "declined" || o.holdOpen != 0 {
			t.Fatalf("ours %+v", o)
		}
	})

	t.Run("capture_after_expiry is posted without the expired hold", func(t *testing.T) {
		cid, acct := e.customer(t, 500_00)
		h, _ := e.card(t, cid, acct)
		v := e.authoriseWith(t, cardnet.AuthoriseRequest{Token: h, Merchant: cardnet.Merchant{ID: "MERCHANT0001"}, Amount: 60_00, ValidityDays: 1})
		if err := e.net.SetBusinessDate(e.net.BusinessDate().AddDate(0, 0, 3)); err != nil {
			t.Fatal(err)
		}
		// The ledger's clock passes the hold's expiry and its worker
		// expires holds.
		if _, err := e.ldb.Owner.Exec(ctx, "INSERT INTO ledger.test_clock (at) VALUES (now() + interval '10 days')"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = e.ldb.Owner.Exec(ctx, "DELETE FROM ledger.test_clock") })
		if _, err := e.ldb.Owner.Exec(ctx, "SELECT ledger.expire_holds(1000)"); err != nil {
			t.Fatal(err)
		}
		e.wantBal(t, acct, bal{500_00, 0, 500_00})
		e.rule(t, cardnet.Rule{Mode: cardnet.ModeCaptureAfterExpiry, Token: h, Count: 1})
		must(t)(e.net.Capture(ctx, v.ID, 60_00))
		e.wantBal(t, acct, bal{440_00, 0, 440_00})
		if o := e.ours(t, v); o.captured != 60_00 || !hasFlag(o, "capture_without_hold") {
			t.Fatalf("ours %+v", o)
		}
		if _, err := e.ldb.Owner.Exec(ctx, "DELETE FROM ledger.test_clock"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("every fault mode landed", func(t *testing.T) {
		applied := e.net.Stats().Counters.Applied
		for _, m := range []cardnet.Mode{cardnet.ModeIssuerTimeout, cardnet.ModeDuplicateAuth, cardnet.ModeDuplicateCapture,
			cardnet.ModeCaptureBeforeAuth, cardnet.ModeCaptureAfterExpiry, cardnet.ModeReversalRacesCapture, cardnet.ModeChargebackAfterRefund} {
			if applied[m] == 0 {
				t.Errorf("fault %s never applied", m)
			}
		}
		if c := e.net.Stats().Counters; c.DuplicateMismatch != 0 || c.IssuerErrors != 0 {
			t.Errorf("counters %+v", c)
		}
	})

	t.Run("mTLS: only the network's certificate is served", func(t *testing.T) {
		cid, acct := e.customer(t, 100_00)
		_, p := e.card(t, cid, acct)
		frame := func(files mtls.Files) error {
			ccfg, err := mtls.ClientConfig(files, "cards")
			if err != nil {
				return err
			}
			c, err := (&tls.Dialer{Config: ccfg}).DialContext(ctx, "tcp", e.issuerAddr)
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			m := iso8583.Message{MTI: "0100", PAN: iso8583.PAN(p), ProcessingCode: "000000", Amount: 1_00,
				TransmissionDateTime: "1221101010", STAN: "999001", LocalTime: "101010", LocalDate: "1221", Expiry: "2912",
				MCC: "5411", POSEntryMode: "012", AcquirerID: "400001", RRN: "999999999001", TerminalID: "TERM0001",
				MerchantID: "INTRUDER", MerchantNameLocation: "X", Currency: "784"}
			b, err := iso8583.Encode(&m)
			if err != nil {
				return err
			}
			if err := cardnet.WriteFrame(c, b); err != nil {
				return err
			}
			_, err = cardnet.ReadFrame(c)
			return err
		}
		if err := frame(e.ca.Issue("intruder")); err == nil {
			t.Fatal("an intruder certificate got an answer")
		}
		var n int
		if err := e.cdb.Super.QueryRow(ctx, "SELECT count(*) FROM cards.messages WHERE stan = '999001'").Scan(&n); err != nil || n != 0 {
			t.Fatalf("intruder frame recorded: %d %v", n, err)
		}
		// No client certificate: the handshake fails.
		pool := tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true} //nolint:gosec // probing the refusal only
		if c, err := (&tls.Dialer{Config: &pool}).DialContext(ctx, "tcp", e.issuerAddr); err == nil {
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := c.Read(make([]byte, 1)); err == nil {
				t.Fatal("served without a client certificate")
			}
			_ = c.Close()
		}
		// Chargebacks: the network only.
		for _, name := range []string{"intruder", "cards"} {
			ccfg, err := mtls.ClientConfig(e.ca.Issue(name), "cards")
			if err != nil {
				t.Fatal(err)
			}
			cl := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: ccfg}}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.cbURL+"/v1/chargebacks", strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := cl.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			cl.CloseIdleConnections()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s: HTTP %d, want 403", name, resp.StatusCode)
			}
		}
	})

	t.Run("every decision has exactly one event, written with it", func(t *testing.T) {
		count := func(q string) int {
			t.Helper()
			var n int
			if err := e.cdb.Super.QueryRow(ctx, q).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		ev := func(typ string) int {
			return count("SELECT count(*) FROM cards.outbox WHERE event_type = '" + typ + "'")
		}
		// Every 0100 or 0120 finished on an authorisation decides it once;
		// those answered without deciding anything write nothing.
		if got, want := ev(processing.TypeDecided), count(`SELECT count(*) FROM cards.messages
			WHERE mti IN ('0100', '0120') AND state = 'done' AND auth_id IS NOT NULL
			AND coalesce(outcome, '') NOT IN ('authorisation already decided by stand-in',
			                                  'stand-in for a card Mizan cannot find')`); got == 0 || got != want {
			t.Errorf("decided events %d, decisions %d", got, want)
		}
		if got, want := ev(processing.TypeCaptureSettled), count(`SELECT count(*) FROM cards.messages
			WHERE mti = '0220' AND state = 'done'`); got == 0 || got != want {
			t.Errorf("capture events %d, done captures %d", got, want)
		}
		if got, want := ev(processing.TypeRefunded), count(`SELECT count(*) FROM cards.messages
			WHERE mti = '0200' AND state = 'done' AND effect_minor > 0`); got == 0 || got != want {
			t.Errorf("refund events %d, refunds %d", got, want)
		}
		if got, want := ev(processing.TypeChargebackPosted), count(`SELECT count(*) FROM cards.disputes
			WHERE state <> 'pending'`); got == 0 || got != want {
			t.Errorf("chargeback events %d, decided disputes %d", got, want)
		}
		if n := count(`SELECT count(*) FROM (SELECT aggregate_id FROM cards.outbox GROUP BY aggregate_id
			HAVING max(sequence) <> count(*)) g`); n != 0 {
			t.Errorf("%d authorisations with a gap in their event sequence", n)
		}
		if n := count(`SELECT count(*) FROM cards.outbox WHERE producer <> 'cards' OR topic <> 'cards.events.v1'
			OR aggregate_type <> 'card_authorisation'`); n != 0 {
			t.Errorf("%d events with the wrong producer, topic or aggregate", n)
		}

		// The outbox write shares the transaction: rolled back, nothing stays.
		st, err := store.New(e.cdb.App)
		if err != nil {
			t.Fatal(err)
		}
		before := count("SELECT count(*) FROM cards.outbox")
		boom := errors.New("roll back")
		err = st.TxEvents(ctx, func(_ *sqlcgen.Queries, emit store.Emit) error {
			if err := emit(outbox.Event{AggregateType: "card_authorisation", AggregateID: uuid.NewString(),
				Type: processing.TypeDecided, Payload: &eventsv1.AuthorisationDecided{}}); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatal(err)
		}
		if after := count("SELECT count(*) FROM cards.outbox"); after != before {
			t.Fatalf("rolled-back transaction left %d outbox rows", after-before)
		}
	})

	t.Run("the publisher delivers the card events to Kafka", func(t *testing.T) {
		brokers := cardstest.StartKafka(t)
		cardstest.CreateTopic(t, brokers, store.Topic)
		var want int
		if err := e.cdb.Super.QueryRow(ctx, "SELECT count(*) FROM cards.outbox").Scan(&want); err != nil {
			t.Fatal(err)
		}
		pub, err := outbox.New(outbox.Config{Schema: store.Schema, DSN: e.cdb.Publisher, AllowInsecureForTests: true,
			Kafka: []kgo.Opt{kgo.SeedBrokers(brokers...)}, LeaseRetry: 100 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		pctx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- pub.Run(pctx) }()
		got := cardstest.Consume(t, brokers, store.Topic, want)
		stop()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		for _, env := range got {
			if env.GetProducer() != "cards" || env.GetPayload() == nil || env.GetSequence() == 0 {
				t.Fatalf("envelope %v", env)
			}
			e.mu.Lock()
			for _, p := range e.pans {
				if bytes.Contains(env.GetPayload().GetValue(), []byte(p)) {
					e.mu.Unlock()
					t.Fatal("a card number reached an event")
				}
			}
			e.mu.Unlock()
		}
		var left int
		if err := e.cdb.Super.QueryRow(ctx, "SELECT count(*) FROM cards.outbox WHERE published_at IS NULL").Scan(&left); err != nil || left != 0 {
			t.Fatalf("%d rows left unpublished (%v)", left, err)
		}
	})

	t.Run("no card number in any log, row or error", func(t *testing.T) {
		out := e.logs.String()
		if !strings.Contains(out, "card issued") || !strings.Contains(out, "authorisation") {
			t.Fatalf("expected log lines missing:\n%.2000s", out)
		}
		var rows []string
		for _, q := range []string{
			"SELECT row_to_json(x)::text FROM cards.cards x", "SELECT row_to_json(x)::text FROM cards.authorisations x",
			"SELECT row_to_json(x)::text FROM cards.messages x", "SELECT row_to_json(x)::text FROM cards.disputes x",
			"SELECT row_to_json(x)::text FROM cards.card_tokens x",
		} {
			r, err := e.cdb.Super.Query(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for r.Next() {
				var s string
				if err := r.Scan(&s); err != nil {
					t.Fatal(err)
				}
				rows = append(rows, s)
			}
			r.Close()
		}
		var ledgerRows string
		if err := e.ldb.Owner.QueryRow(ctx, "SELECT coalesce(string_agg(row_to_json(x)::text, ''), '') FROM ledger.transactions x").Scan(&ledgerRows); err != nil {
			t.Fatal(err)
		}
		all := out + strings.Join(rows, "\n") + ledgerRows
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, p := range e.pans {
			if strings.Contains(all, p) || strings.Contains(all, p[6:12]) {
				t.Fatalf("a card number reached a log or row")
			}
		}
		if len(rows) == 0 {
			t.Fatal("no rows scanned")
		}
	})
}
