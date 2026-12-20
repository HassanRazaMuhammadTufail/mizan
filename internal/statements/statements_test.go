package statements_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const (
	acct   = "6f1d2c3e-0000-4000-8000-00000000a001"
	fullIB = "AE07 0331 2345 6789 0123 456"
	debit  = ledgerv1.EntrySide_ENTRY_SIDE_DEBIT
	credit = ledgerv1.EntrySide_ENTRY_SIDE_CREDIT
	posted = ledgerv1.TransactionKind_TRANSACTION_KIND_POSTED
	pend   = ledgerv1.TransactionKind_TRANSACTION_KIND_PENDING
	settle = ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING
)

// fakeLedger serves a fixed entry list, oldest first as stored.
type fakeLedger struct {
	acct  *ledgerv1.Account
	items []*ledgerv1.ListEntriesResponse_Item // oldest first
	// moving makes the posted balance change on every read.
	moving bool
	reads  int
}

func (f *fakeLedger) GetAccount(_ context.Context, _ *ledgerv1.GetAccountRequest, _ ...grpc.CallOption) (*ledgerv1.Account, error) {
	a := proto.Clone(f.acct).(*ledgerv1.Account)
	if f.moving {
		f.reads++
		a.PostedBalanceMinor += int64(f.reads)
	}
	return a, nil
}

func (f *fakeLedger) ListEntries(_ context.Context, in *ledgerv1.ListEntriesRequest, _ ...grpc.CallOption) (*ledgerv1.ListEntriesResponse, error) {
	// newest first, paged by an index token
	n := len(f.items)
	start := 0
	if in.GetPageToken() != "" {
		start, _ = strconv.Atoi(in.GetPageToken())
	}
	size := int(in.GetPageSize())
	if size == 0 {
		size = 50
	}
	out := &ledgerv1.ListEntriesResponse{}
	i := start
	for ; i < n && i < start+size; i++ {
		out.Items = append(out.Items, f.items[n-1-i])
	}
	if i < n {
		out.NextPageToken = strconv.Itoa(i)
	}
	return out, nil
}

func item(day string, at string, kind ledgerv1.TransactionKind, code, desc, ref string, side ledgerv1.EntrySide, amt int64) *ledgerv1.ListEntriesResponse_Item {
	d, _ := time.Parse(time.DateOnly, day)
	ts, err := time.Parse(time.RFC3339, at)
	if err != nil {
		panic(err)
	}
	return &ledgerv1.ListEntriesResponse_Item{
		Entry:         &ledgerv1.Entry{AccountId: acct, Side: side, AmountMinor: amt, Currency: "AED"},
		TransactionId: uuid.NewSHA1(uuid.NameSpaceOID, []byte(day+at+code+desc)).String(),
		Kind:          kind, Code: code, Description: desc, ExternalRef: ref,
		EffectiveDate: &date.Date{Year: int32(d.Year()), Month: int32(d.Month()), Day: int32(d.Day())}, //nolint:gosec // test dates
		PostedAt:      timestamppb.New(ts),
	}
}

// february is the scenario: a month with money in and out, a hold, entries on
// the first and last business day, and entries just outside the month. Times
// are UTC; Dubai is UTC+4, so 20:00Z on the 31st is midnight on the 1st.
func february() *fakeLedger {
	items := []*ledgerv1.ListEntriesResponse_Item{
		item("2026-01-30", "2026-01-30T08:00:00Z", posted, "payment_in", "Salary January", "E2E-0001", credit, 100000),
		// Last second of January in Dubai: before the period.
		item("2026-01-31", "2026-01-31T19:59:59Z", posted, "transfer", "Rent to landlord", "", debit, 2500),
		// First second of February in Dubai, still the 31st in UTC: in the period.
		item("2026-02-01", "2026-01-31T20:00:00Z", posted, "payment_in", "Transfer from Sara", "E2E-0002", credit, 50000),
		item("2026-02-01", "2026-02-01T05:30:00Z", pend, "card_auth", "Card authorisation, Carrefour", "AUTH-77", debit, 3000),
		item("2026-02-03", "2026-02-03T10:15:00Z", posted, "transfer", "Groceries\nsplit <with> & friends", "", debit, 12000),
		item("2026-02-10", "2026-02-10T09:00:00Z", settle, "card_auth", "Card capture, Carrefour", "AUTH-77", debit, 1800),
		// Last business day, 00:30 on 1 March in Dubai but 28 February in UTC.
		item("2026-02-28", "2026-02-28T20:30:00Z", posted, "payment_in", "Refund", "E2E-0003", credit, 7500),
		// Next month: neither a line nor a hold of February.
		item("2026-03-01", "2026-02-28T20:30:01Z", posted, "transfer", "March rent", "", debit, 400),
		item("2026-03-01", "2026-03-01T06:00:00Z", pend, "card_auth", "Card authorisation, Noon", "AUTH-78", debit, 900),
	}
	return &fakeLedger{
		acct: &ledgerv1.Account{Id: acct, Code: "cust:x:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: "AED",
			PostedBalanceMinor: 100000 - 2500 + 50000 - 12000 - 1800 + 7500 - 400},
		items: items,
	}
}

func gen(l statements.Ledger) *statements.Generator {
	return &statements.Generator{Ledger: l, PageSize: 3,
		Now: func() time.Time { return time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC) }}
}

var req = statements.Request{AccountID: acct, Month: "2026-02", IBAN: fullIB, Holder: "Test Customer"}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(p, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p) //nolint:gosec // fixed test path
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from the golden file (rerun with -update to see the diff in git)\n--- got ---\n%s", name, got)
	}
}

func TestGoldenAndIdentity(t *testing.T) {
	st, err := gen(february()).Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	j, err := st.JSON()
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "feb2026.json", j)
	golden(t, "feb2026.txt", st.Text())

	if st.OpeningBalanceMinor != 97500 || st.ClosingBalanceMinor != 141200 {
		t.Errorf("opening %d closing %d", st.OpeningBalanceMinor, st.ClosingBalanceMinor)
	}
	// opening + credits - debits = closing, and closing = the ledger's
	// balance (140800) less the March entry (-400).
	if st.OpeningBalanceMinor+st.Totals.CreditsMinor-st.Totals.DebitsMinor != st.ClosingBalanceMinor {
		t.Error("balance identity broken")
	}
	if st.Totals.DebitCount != 2 || st.Totals.CreditCount != 2 || st.Totals.HoldCount != 1 {
		t.Errorf("totals %+v", st.Totals)
	}
	if len(st.Entries) != 4 || st.Entries[0].BusinessDate != "2026-02-01" || st.Entries[3].BusinessDate != "2026-02-28" {
		t.Fatalf("entries %+v", st.Entries)
	}
	// Dubai versus UTC midnight: the first entry was posted at 20:00Z on 31
	// January, which is midnight on 1 February in Dubai.
	if got := st.Entries[0].PostedAt; got != "2026-02-01T00:00:00+04:00" {
		t.Errorf("posted_at %s", got)
	}
	if got := st.Entries[3].PostedAt; got != "2026-03-01T00:30:00+04:00" || st.Entries[3].BusinessDate != "2026-02-28" {
		t.Errorf("last entry %s on %s", got, st.Entries[3].BusinessDate)
	}
	// A hold is listed apart and moves no balance: 97500+50000-12000-1800+7500.
	if len(st.Holds) != 1 || st.Holds[0].AmountMinor != 3000 || st.Holds[0].BusinessDate != "2026-02-01" {
		t.Errorf("holds %+v", st.Holds)
	}
	if st.Entries[1].RunningBalanceMinor != 135500 {
		t.Errorf("running %d", st.Entries[1].RunningBalanceMinor)
	}
	if err := statements.Verify(st); err != nil {
		t.Error(err)
	}
}

func TestMaskedIBANOnly(t *testing.T) {
	st, err := gen(february()).Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	j, _ := st.JSON()
	for _, out := range [][]byte{j, st.Text()} {
		s := string(out)
		if !strings.Contains(s, "AE07****3456") {
			t.Error("masked IBAN missing")
		}
		for _, leak := range []string{"0331", "2345 6789", "AE070331234567890123456", "cust:"} {
			if strings.Contains(s, leak) {
				t.Errorf("output leaks %q", leak)
			}
		}
	}
	// No IBAN or holder: nothing printed for them.
	r := req
	r.IBAN, r.Holder = "", ""
	st, err = gen(february()).Generate(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if st.Account.IBANMasked != "" || st.Account.Holder != "" || strings.Contains(string(st.Text()), "Holder") {
		t.Error("optional fields printed")
	}
}

func TestDeterministic(t *testing.T) {
	var firstJSON, firstText []byte
	for i, page := range []int32{1, 3, 500} {
		g := gen(february())
		g.PageSize = page
		st, err := g.Generate(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		j, _ := st.JSON()
		if i == 0 {
			firstJSON, firstText = j, st.Text()
			continue
		}
		if !bytes.Equal(j, firstJSON) || !bytes.Equal(st.Text(), firstText) {
			t.Fatalf("page size %d changed the output", page)
		}
	}
	// The hash is the SHA-256 of the JSON with the hash field emptied.
	st, _ := statements.Decode(firstJSON)
	h := st.ContentHash
	st.ContentHash = ""
	blank, _ := st.JSON()
	sum := sha256.Sum256(blank)
	if want := "sha256:" + hex.EncodeToString(sum[:]); h != want {
		t.Errorf("hash %s, want %s", h, want)
	}
	if !strings.Contains(string(firstText), h) {
		t.Error("text format does not carry the JSON's hash")
	}
}

func TestGenerationFailsLoudly(t *testing.T) {
	ctx := context.Background()
	t.Run("an entry missing from the list", func(t *testing.T) {
		f := february()
		f.items = append(f.items[:4:4], f.items[5:]...) // drop the 3 Feb transfer
		if _, err := gen(f).Generate(ctx, req); !errors.Is(err, statements.ErrBalanceMismatch) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("an amount altered", func(t *testing.T) {
		f := february()
		f.items[2].Entry.AmountMinor++
		if _, err := gen(f).Generate(ctx, req); !errors.Is(err, statements.ErrBalanceMismatch) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a side flipped", func(t *testing.T) {
		f := february()
		f.items[4].Entry.Side = credit
		if _, err := gen(f).Generate(ctx, req); !errors.Is(err, statements.ErrBalanceMismatch) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("the ledger balance is not the entries'", func(t *testing.T) {
		f := february()
		f.acct.PostedBalanceMinor += 100
		if _, err := gen(f).Generate(ctx, req); !errors.Is(err, statements.ErrBalanceMismatch) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("the ledger moves while reading", func(t *testing.T) {
		f := february()
		f.moving = true
		if _, err := gen(f).Generate(ctx, req); !errors.Is(err, statements.ErrLedgerMoved) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("entries out of date order", func(t *testing.T) {
		f := february()
		f.items[2], f.items[5] = f.items[5], f.items[2]
		if _, err := gen(f).Generate(ctx, req); !errors.Is(err, statements.ErrBadLedgerData) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("another currency", func(t *testing.T) {
		f := february()
		f.items[2].Entry.Currency = "USD"
		if _, err := gen(f).Generate(ctx, req); !errors.Is(err, statements.ErrBadLedgerData) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("not a customer account", func(t *testing.T) {
		f := february()
		f.acct.AccountClass = ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT
		if _, err := gen(f).Generate(ctx, req); !errors.Is(err, statements.ErrBadRequest) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("the month is not over", func(t *testing.T) {
		g := gen(february())
		// 28 February 23:59 in Dubai is still February.
		g.Now = func() time.Time { return time.Date(2026, 2, 28, 19, 59, 0, 0, time.UTC) }
		if _, err := g.Generate(ctx, req); !errors.Is(err, statements.ErrMonthNotOver) {
			t.Errorf("err = %v", err)
		}
		// 20:00Z on the 28th is midnight on 1 March in Dubai: over.
		g.Now = func() time.Time { return time.Date(2026, 2, 28, 20, 0, 0, 0, time.UTC) }
		if _, err := g.Generate(ctx, req); err != nil {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("bad requests", func(t *testing.T) {
		for _, r := range []statements.Request{
			{AccountID: acct, Month: "2026-13"}, {AccountID: acct, Month: "26-02"},
			{AccountID: "nope", Month: "2026-02"}, {AccountID: acct, Month: "2026-02", IBAN: "AE00"},
		} {
			if _, err := gen(february()).Generate(ctx, r); !errors.Is(err, statements.ErrBadRequest) {
				t.Errorf("%+v: err = %v", r, err)
			}
		}
	})
}

func TestVerifyCatchesTampering(t *testing.T) {
	st, err := gen(february()).Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	j, _ := st.JSON()
	fresh := func() *statements.Statement {
		s, err := statements.Decode(j)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := statements.Verify(fresh()); err != nil {
		t.Fatalf("untouched: %v", err)
	}
	for name, edit := range map[string]func(*statements.Statement){
		"an amount":      func(s *statements.Statement) { s.Entries[1].DebitMinor++ },
		"a description":  func(s *statements.Statement) { s.Entries[1].Description = "Gift" },
		"a line removed": func(s *statements.Statement) { s.Entries = append(s.Entries[:1], s.Entries[2:]...) },
		"the closing":    func(s *statements.Statement) { s.ClosingBalanceMinor += 100 },
		"the opening":    func(s *statements.Statement) { s.OpeningBalanceMinor += 100 },
		"a total":        func(s *statements.Statement) { s.Totals.CreditsMinor++ },
		"a date":         func(s *statements.Statement) { s.Entries[0].BusinessDate = "2026-03-01" },
	} {
		s := fresh()
		edit(s)
		if err := statements.Verify(s); !errors.Is(err, statements.ErrTampered) {
			t.Errorf("%s edited: err = %v", name, err)
		}
		// A forger who also fixes the hash is still caught by the arithmetic,
		// except for edits the arithmetic cannot see (description).
		if name == "a description" {
			continue
		}
		_ = s.Seal()
		if err := statements.Verify(s); !errors.Is(err, statements.ErrTampered) {
			t.Errorf("%s edited and re-hashed: err = %v", name, err)
		}
	}
	if _, err := statements.Decode(bytes.Replace(j, []byte(`"seq"`), []byte(`"sequence"`), 1)); err == nil {
		t.Error("unknown field accepted")
	}
	if _, err := statements.Decode(bytes.Replace(j, []byte("mizan.statement/1"), []byte("mizan.statement/2"), 1)); err == nil {
		t.Error("another schema version accepted")
	}
}

func TestFormatMinor(t *testing.T) {
	for _, c := range []struct {
		m    int64
		exp  int
		want string
	}{
		{0, 2, "0.00"}, {5, 2, "0.05"}, {123456, 2, "1,234.56"}, {-123456, 2, "-1,234.56"},
		{100000000, 2, "1,000,000.00"}, {1500, 3, "1.500"}, {42, 0, "42"}, {1000, 0, "1,000"},
		{-9223372036854775808, 2, "-92,233,720,368,547,758.08"},
	} {
		if got := statements.FormatMinor(c.m, c.exp); got != c.want {
			t.Errorf("FormatMinor(%d,%d) = %q, want %q", c.m, c.exp, got, c.want)
		}
	}
}

func TestEmptyMonth(t *testing.T) {
	f := february()
	r := req
	r.Month = "2025-12"
	f.items = f.items[:0]
	f.acct.PostedBalanceMinor = 0
	st, err := gen(f).Generate(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if st.OpeningBalanceMinor != 0 || st.ClosingBalanceMinor != 0 || len(st.Entries) != 0 || !strings.Contains(string(st.Text()), "No transactions") {
		t.Errorf("%+v", st)
	}
	j, _ := st.JSON()
	if !strings.Contains(string(j), `"entries": []`) {
		t.Error("an empty month must encode entries as [], not null")
	}
}
