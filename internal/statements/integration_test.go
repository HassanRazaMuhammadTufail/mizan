package statements_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

// statementsIdentity is the certificate name the generator uses in these
// tests. The ledger's policy has no row for a "statements" service yet (see
// docs/design/statements.md), so the tests use "product", which may call
// both GetAccount and ListEntries.
const statementsIdentity = "product"

func leg(acct string, side ledgerv1.EntrySide, amt int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountId: acct, Side: side, AmountMinor: amt, Currency: "AED"}
}

func actor(a string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), service.ActorHeader, a)
}

// tamperedLedger hides one entry from ListEntries.
type tamperedLedger struct {
	statements.Ledger
	drop int
}

func (t tamperedLedger) ListEntries(ctx context.Context, in *ledgerv1.ListEntriesRequest, o ...grpc.CallOption) (*ledgerv1.ListEntriesResponse, error) {
	r, err := t.Ledger.ListEntries(ctx, in, o...)
	if err == nil && len(r.Items) > t.drop {
		r.Items = append(r.Items[:t.drop:t.drop], r.Items[t.drop+1:]...)
	}
	return r, err
}

func TestIntegrationStatementFromRealLedger(t *testing.T) {
	ctx := context.Background()
	ldb := ledgertest.New(t)
	ca := mtlstest.NewCA(t, "test CA")

	// The ledger as it runs for real: mTLS, certificate identity, policy.
	scfg, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(store.New(ldb.App), service.CertIdentity{}, slog.New(slog.DiscardHandler))
	srv := service.NewGRPCServer(svc, service.ServerOptions{Credentials: credentials.NewTLS(scfg),
		Policy: service.LedgerPolicy(), Caller: service.CertService, Logger: slog.New(slog.DiscardHandler)})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(c)
	})
	client := func(name string) ledgerv1.LedgerServiceClient {
		t.Helper()
		var cfg *tls.Config
		if cfg, err = mtls.ClientConfig(ca.Issue(name), "ledger"); err != nil {
			t.Fatal(err)
		}
		c, conn, err := statements.Dial(ln.Addr().String(), credentials.NewTLS(cfg))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return c
	}
	prove, payments := client("prove"), client("payments")

	open := func(r *ledgerv1.OpenAccountRequest) string {
		t.Helper()
		a, err := prove.OpenAccount(actor("system:stmt-test"), r)
		if err != nil {
			t.Fatalf("open %s: %v", r.GetCode(), err)
		}
		return a.GetId()
	}
	settlement := func(code string) string {
		return open(&ledgerv1.OpenAccountRequest{Code: code, Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"})
	}
	customer := func() string {
		c := uuid.NewString()
		return open(&ledgerv1.OpenAccountRequest{Code: "cust:" + c + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED", CustomerId: c, ProductCode: "current",
			BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS})
	}
	aani, cards := settlement("settlement:stmt-aani:AED"), settlement("settlement:stmt-cards:AED")
	a, b := customer(), customer()

	// Put the first business day in January 2026 and walk it forward by
	// closing days as the ledger service does.
	if _, err := ldb.Owner.Exec(ctx, `UPDATE ledger.business_days SET business_date = '2026-01-30' WHERE status = 'open'`); err != nil {
		t.Fatal(err)
	}
	openDay := func() string {
		var d string
		if err := ldb.Owner.QueryRow(ctx, `SELECT business_date::text FROM ledger.business_days WHERE status = 'open'`).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	advanceTo := func(day string) {
		t.Helper()
		for openDay() != day {
			if openDay() > day {
				t.Fatalf("open day %s is past %s", openDay(), day)
			}
			err := db.WithIdentity(ctx, ldb.App, db.Identity{Service: "ledger", Actor: "system:eod"}, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `SELECT ledger.close_business_day()`)
				return err
			})
			if err != nil {
				t.Fatalf("close day: %v", err)
			}
		}
	}
	post := func(code string, entries ...*ledgerv1.Entry) {
		t.Helper()
		if _, err := payments.Post(actor("system:stmt-test"), &ledgerv1.PostRequest{IdempotencyKey: uuid.NewString(), Code: code, Entries: entries}); err != nil {
			t.Fatalf("post %s: %v", code, err)
		}
	}
	hold := func(amt int64, desc string) string {
		t.Helper()
		h, err := payments.CreateHold(actor("system:stmt-test"), &ledgerv1.CreateHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth",
			Description: desc, Entries: []*ledgerv1.Entry{leg(a, debit, amt), leg(cards, credit, amt)}})
		if err != nil {
			t.Fatalf("hold: %v", err)
		}
		return h.GetId()
	}

	advanceTo("2026-01-30")
	post("payment_in", leg(aani, debit, 100000), leg(a, credit, 100000))
	advanceTo("2026-01-31")
	post("transfer", leg(a, debit, 2500), leg(b, credit, 2500))
	// First business day of February.
	advanceTo("2026-02-01")
	post("payment_in", leg(aani, debit, 50000), leg(a, credit, 50000))
	hold(3000, "open at month end")
	toSettle := hold(2000, "to be captured")
	toVoid := hold(500, "to be released")
	advanceTo("2026-02-02")
	if _, err := payments.VoidHold(actor("system:stmt-test"), &ledgerv1.VoidHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth", PendingId: toVoid}); err != nil {
		t.Fatal(err)
	}
	advanceTo("2026-02-03")
	post("transfer", leg(a, debit, 12000), leg(b, credit, 12000))
	advanceTo("2026-02-10")
	if _, err := payments.SettleHold(actor("system:stmt-test"), &ledgerv1.SettleHoldRequest{IdempotencyKey: uuid.NewString(), Code: "card_auth",
		PendingId: toSettle, AmountMinor: 1800}); err != nil {
		t.Fatal(err)
	}
	// Last business day of February.
	advanceTo("2026-02-28")
	post("payment_in", leg(aani, debit, 7500), leg(a, credit, 7500))
	// Just across the boundary.
	advanceTo("2026-03-01")
	post("transfer", leg(a, debit, 400), leg(b, credit, 400))
	hold(900, "next month")

	gen := &statements.Generator{Ledger: client(statementsIdentity), PageSize: 2,
		Now: func() time.Time { return time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC) }}
	rq := statements.Request{AccountID: a, Month: "2026-02", IBAN: "AE07 0331 2345 6789 0123 456", Holder: "Test Customer"}

	st, err := gen.Generate(ctx, rq)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	t.Run("figures", func(t *testing.T) {
		if st.OpeningBalanceMinor != 97500 || st.ClosingBalanceMinor != 141200 {
			t.Errorf("opening %d closing %d", st.OpeningBalanceMinor, st.ClosingBalanceMinor)
		}
		if st.OpeningBalanceMinor+st.Totals.CreditsMinor-st.Totals.DebitsMinor != st.ClosingBalanceMinor {
			t.Error("opening + credits - debits != closing")
		}
		want := []struct {
			day         string
			debit, cred int64
			bal         int64
			kind        string
		}{
			{"2026-02-01", 0, 50000, 147500, "posted"},
			{"2026-02-03", 12000, 0, 135500, "posted"},
			{"2026-02-10", 1800, 0, 133700, "post_pending"},
			{"2026-02-28", 0, 7500, 141200, "posted"},
		}
		if len(st.Entries) != len(want) {
			t.Fatalf("%d entries: %+v", len(st.Entries), st.Entries)
		}
		for i, w := range want {
			l := st.Entries[i]
			if l.BusinessDate != w.day || l.DebitMinor != w.debit || l.CreditMinor != w.cred || l.RunningBalanceMinor != w.bal || l.Kind != w.kind {
				t.Errorf("line %d = %+v, want %+v", i+1, l, w)
			}
		}
		// Three holds were placed in February, none is in a balance, and the
		// March hold is not listed.
		if len(st.Holds) != 3 || st.Holds[0].AmountMinor != 3000 || st.Holds[1].AmountMinor != 2000 || st.Holds[2].AmountMinor != 500 {
			t.Errorf("holds %+v", st.Holds)
		}
		if st.Account.IBANMasked != "AE07****3456" {
			t.Errorf("iban %q", st.Account.IBANMasked)
		}
	})

	t.Run("closing equals the ledger's balance at month end, from the database", func(t *testing.T) {
		var bal int64
		err := ldb.Owner.QueryRow(ctx, `
			SELECT coalesce(sum(CASE e.side WHEN 'credit' THEN e.amount ELSE -e.amount END), 0)
			FROM ledger.entries e JOIN ledger.transactions t ON t.id = e.transaction_id
			WHERE e.account_id = $1 AND t.kind IN ('posted', 'post_pending') AND e.effective_date <= '2026-02-28'`, a).Scan(&bal)
		if err != nil {
			t.Fatal(err)
		}
		if bal != st.ClosingBalanceMinor {
			t.Errorf("database says %d, statement says %d", bal, st.ClosingBalanceMinor)
		}
	})

	t.Run("other months", func(t *testing.T) {
		jan, err := gen.Generate(ctx, statements.Request{AccountID: a, Month: "2026-01"})
		if err != nil {
			t.Fatal(err)
		}
		if jan.OpeningBalanceMinor != 0 || jan.ClosingBalanceMinor != 97500 || len(jan.Entries) != 2 || len(jan.Holds) != 0 {
			t.Errorf("january %+v", jan)
		}
		dec, err := gen.Generate(ctx, statements.Request{AccountID: a, Month: "2025-12"})
		if err != nil {
			t.Fatal(err)
		}
		if dec.ClosingBalanceMinor != 0 || len(dec.Entries) != 0 {
			t.Errorf("december %+v", dec)
		}
		// The counterparty's account is a mirror image: it received what a paid.
		bs, err := gen.Generate(ctx, statements.Request{AccountID: b, Month: "2026-02"})
		if err != nil {
			t.Fatal(err)
		}
		if bs.OpeningBalanceMinor != 2500 || bs.ClosingBalanceMinor != 14500 {
			t.Errorf("b: %d -> %d", bs.OpeningBalanceMinor, bs.ClosingBalanceMinor)
		}
	})

	t.Run("deterministic", func(t *testing.T) {
		again, err := (&statements.Generator{Ledger: client(statementsIdentity), Now: gen.Now}).Generate(ctx, rq)
		if err != nil {
			t.Fatal(err)
		}
		j1, _ := st.JSON()
		j2, _ := again.JSON()
		if !bytes.Equal(j1, j2) || !bytes.Equal(st.Text(), again.Text()) || st.ContentHash != again.ContentHash {
			t.Error("two generations of the same ledger state differ")
		}
		if err := statements.Verify(again); err != nil {
			t.Error(err)
		}
	})

	t.Run("a tampered entry list fails loudly", func(t *testing.T) {
		// Newest first: 0 is March's hold and 5 to 7 are February's holds;
		// they move no balance, so hiding one cannot be detected from
		// balances (holds are information only). The rest are movements.
		for _, drop := range []int{1, 2, 3, 4, 8, 9, 10} {
			g := &statements.Generator{Ledger: tamperedLedger{Ledger: client(statementsIdentity), drop: drop}, Now: gen.Now}
			if _, err := g.Generate(ctx, rq); !errors.Is(err, statements.ErrBalanceMismatch) {
				t.Errorf("dropping item %d: err = %v", drop, err)
			}
		}
	})

	t.Run("the ledger's policy decides who may read", func(t *testing.T) {
		// customers may read an account but not list its entries; an unknown
		// service may do neither.
		for _, name := range []string{"customers", "intruder"} {
			g := &statements.Generator{Ledger: client(name), Now: gen.Now}
			_, err := g.Generate(ctx, rq)
			if status.Code(err) != codes.PermissionDenied || ledgererr.Reason(err) != "RPC_NOT_ALLOWED" {
				t.Errorf("%s: err = %v", name, err)
			}
		}
	})

	t.Run("not a customer account", func(t *testing.T) {
		if _, err := gen.Generate(ctx, statements.Request{AccountID: aani, Month: "2026-02"}); !errors.Is(err, statements.ErrBadRequest) {
			t.Errorf("err = %v", err)
		}
	})
}
