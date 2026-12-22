package goaml

import (
	"bytes"
	"encoding/xml"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
)

var update = flag.Bool("update", false, "rewrite golden files")

func ibn(t testing.TB, bank, acct string) string {
	t.Helper()
	i, err := iban.New("AE", bank, strings.Repeat("0", 16-len(acct))+acct)
	if err != nil {
		t.Fatal(err)
	}
	return i.Electronic()
}

func ts(d, h, m int) time.Time { return time.Date(2026, 3, d, h, m, 0, 0, Dubai) }

func mizanAcct(t testing.TB, acct, name string) *Account {
	return &Account{InstitutionName: "Mizan Bank (fictional)", SWIFT: "MIZNAEAA", IBAN: ibn(t, "999", acct), CurrencyCode: "AED", AccountName: name, ClientNumber: "C-" + acct}
}

func other(t testing.TB, acct, name string) *Account {
	return &Account{InstitutionName: "Fictional Gulf Bank", IBAN: ibn(t, "991", acct), CurrencyCode: "AED", AccountName: name}
}

func base(t testing.TB) Report {
	return Report{
		RentityID: 1001, SubmissionCode: "E", ReportCode: "STR", EntityReference: "MZN-STR-0001",
		SubmissionDate: ts(20, 9, 0), Reason: "Test reason.",
		Transactions: []Transaction{{
			Number: "T1", Date: ts(1, 10, 0), ModeCode: "O", AmountMinor: 1050,
			From: Party{MyClient: true, FundsCode: "L", Country: "AE", Account: mizanAcct(t, "0000000001", "Rashid Almaren")},
			To:   Party{FundsCode: "L", Country: "AE", Account: other(t, "0000000002", "Zayna Qutayba")},
		}},
		Indicators: []string{"STRUCTURING"},
	}
}

func me(t testing.TB, acct string, p Person) Party {
	return Party{MyClient: true, FundsCode: "L", Country: "AE", Account: mizanAcct(t, acct, p.FirstName+" "+p.LastName), Person: &p}
}

func fixtures(t testing.TB) map[string]Report {
	rashid := Person{FirstName: "Rashid", LastName: "Almaren", Nationality1: "AE", Occupation: "Shop assistant"}
	var structTx []Transaction
	for i, amt := range []int64{4_900_000, 4_850_000, 4_950_000, 4_900_000} {
		structTx = append(structTx, Transaction{
			Number: "S" + string(rune('1'+i)), Date: ts(2+i, 11, 15), ModeCode: "O", AmountMinor: amt,
			From: Party{FundsCode: "K", Country: "AE", Person: &Person{FirstName: "Unknown", LastName: "Depositor"}},
			To:   me(t, "0000000011", rashid),
		})
	}
	structuring := Report{RentityID: 1001, SubmissionCode: "E", ReportCode: "STR", EntityReference: "MZN-STR-0101",
		SubmissionDate: ts(20, 9, 0), Reason: "Four cash deposits just under AED 50,000 in four days.",
		Action: "Account monitored.", Transactions: structTx, Indicators: []string{"STRUCTURING", "CASH_INTENSIVE"}}

	funnel := Report{RentityID: 1001, SubmissionCode: "E", ReportCode: "SAR", EntityReference: "MZN-SAR-0102",
		SubmissionDate: ts(20, 9, 0), Reason: "Inbound transfers moved out within minutes.",
		Transactions: []Transaction{
			{Number: "F1", Date: ts(5, 9, 0), ModeCode: "O", AmountMinor: 12_500_001,
				From: Party{FundsCode: "L", Country: "AE", Account: other(t, "0000000021", "Hamda Zuhayr")},
				To:   me(t, "0000000012", Person{FirstName: "Tariq", LastName: "Belmont", Nationality1: "AE"})},
			{Number: "F2", Date: ts(5, 9, 12), ModeCode: "O", AmountMinor: 12_400_000,
				From: me(t, "0000000012", Person{FirstName: "Tariq", LastName: "Belmont", Nationality1: "AE"}),
				To:   Party{FundsCode: "L", Country: "AE", Account: other(t, "0000000022", "Yusra Kenzi")}},
		}, Indicators: []string{"RAPID_IN_OUT"}}

	ring := Report{RentityID: 1001, SubmissionCode: "E", ReportCode: "STR", EntityReference: "MZN-STR-0103",
		SubmissionDate: ts(20, 9, 0), Reason: "Round-amount transfers circulating between three customers.",
		Transactions: []Transaction{
			{Number: "R1", Date: ts(7, 14, 0), ModeCode: "O", AmountMinor: 10_000_000,
				From: me(t, "0000000013", Person{FirstName: "Ilyas", LastName: "Marwen"}),
				To:   me(t, "0000000014", Person{FirstName: "Noor", LastName: "Sadeem"})},
			{Number: "R2", Date: ts(7, 15, 0), ModeCode: "O", AmountMinor: 10_000_000,
				From: me(t, "0000000014", Person{FirstName: "Noor", LastName: "Sadeem"}),
				To:   me(t, "0000000013", Person{FirstName: "Ilyas", LastName: "Marwen"})},
		}, Indicators: []string{"ROUND_AMOUNT_RING"}}
	return map[string]Report{"structuring": structuring, "funnel": funnel, "ring": ring}
}

func TestGolden(t *testing.T) {
	for name, r := range fixtures(t) {
		t.Run(name, func(t *testing.T) {
			got, err := Build(r)
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join("testdata", name+".golden.xml")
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
				t.Errorf("output differs from %s (run with -update to rewrite)\n%s", p, got)
			}
			if strings.Contains(string(got), ibn(t, "999", "0000000011")) {
				t.Error("full IBAN leaked")
			}
		})
	}
}

func TestDeterministic(t *testing.T) {
	r := fixtures(t)["structuring"]
	a, _ := Build(r)
	for i := 0; i < 20; i++ {
		b, _ := Build(r)
		if !bytes.Equal(a, b) {
			t.Fatal("not deterministic")
		}
	}
}

func TestHostileNarrative(t *testing.T) {
	r := base(t)
	r.Reason = `a</reason><injected x="1"/>&amp; ]]> <![CDATA[ "q" 'a'`
	out, err := Build(r)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, bad := range []string{"<injected", "]]>", "<![CDATA["} {
		if strings.Contains(s, bad) {
			t.Errorf("output contains %q", bad)
		}
	}
	if !strings.Contains(s, "&amp;amp;") || !strings.Contains(s, "]]&gt;") {
		t.Errorf("escaping missing: %s", s)
	}
	if n := strings.Count(s, "<reason>"); n != 1 {
		t.Errorf("reason elements: %d", n)
	}
}

func TestControlCharactersRefused(t *testing.T) {
	for _, c := range []string{"\x00", "\x01", "\x08", "\x0b", "\x0c", "\r", "\x1b", "\x7f", "\u0085", "\ufffe", "\xff"} {
		r := base(t)
		r.Reason = "ab" + c + "cd"
		_, err := Build(r)
		var f *FieldError
		if !errors.As(err, &f) || f.Path != "report/reason" {
			t.Errorf("%q: err = %v", c, err)
		}
		if err != nil && strings.Contains(err.Error(), "cd") {
			t.Error("error echoes value")
		}
	}
	r := base(t)
	r.Reason = "line1\n\tline2 \u0627\u0644"
	if _, err := Build(r); err != nil {
		t.Errorf("newline/tab/unicode refused: %v", err)
	}
}

func TestRequiredFields(t *testing.T) {
	cases := []struct {
		name, path string
		mut        func(*Report)
	}{
		{"rentity", "report/rentity_id", func(r *Report) { r.RentityID = 0 }},
		{"subcode", "report/submission_code", func(r *Report) { r.SubmissionCode = "X" }},
		{"repcode", "report/report_code", func(r *Report) { r.ReportCode = "CTR" }},
		{"ref", "report/entity_reference", func(r *Report) { r.EntityReference = "" }},
		{"date", "report/submission_date", func(r *Report) { r.SubmissionDate = time.Time{} }},
		{"reason", "report/reason", func(r *Report) { r.Reason = "  " }},
		{"toolong", "report/reason", func(r *Report) { r.Reason = strings.Repeat("x", MaxReason+1) }},
		{"notx", "report/transaction", func(r *Report) { r.Transactions = nil }},
		{"noind", "report/report_indicators/indicator", func(r *Report) { r.Indicators = nil }},
		{"badind", "report/report_indicators/indicator[1]", func(r *Report) { r.Indicators = []string{"bad ind"} }},
		{"txnum", "report/transaction[1]/transactionnumber", func(r *Report) { r.Transactions[0].Number = "" }},
		{"txdate", "report/transaction[1]/date_transaction", func(r *Report) { r.Transactions[0].Date = time.Time{} }},
		{"amount0", "report/transaction[1]/amount_local", func(r *Report) { r.Transactions[0].AmountMinor = 0 }},
		{"amountneg", "report/transaction[1]/amount_local", func(r *Report) { r.Transactions[0].AmountMinor = -5 }},
		{"noclient", "report/transaction[1]", func(r *Report) { r.Transactions[0].From.MyClient = false }},
		{"nocountry", "report/transaction[1]/t_from_my_client/from_country", func(r *Report) { r.Transactions[0].From.Country = "" }},
		{"noparty", "report/transaction[1]/t_to", func(r *Report) { r.Transactions[0].To.Account = nil }},
		{"badiban", "report/transaction[1]/t_to/to_account/iban", func(r *Report) { r.Transactions[0].To.Account.IBAN = "AE000000000000000000000" }},
		{"noibannoref", "report/transaction[1]/t_to/to_account", func(r *Report) { r.Transactions[0].To.Account.IBAN = "" }},
		{"badref", "report/transaction[1]/t_to/to_account", func(r *Report) {
			r.Transactions[0].To.Account.IBAN, r.Transactions[0].To.Account.Ref = "", "a b"
		}},
		{"ibanandref", "report/transaction[1]/t_to/to_account", func(r *Report) { r.Transactions[0].To.Account.Ref = "acct-1" }},
		{"noinst", "report/transaction[1]/t_to/to_account/institution_name", func(r *Report) { r.Transactions[0].To.Account.InstitutionName = "" }},
		{"nolast", "report/transaction[1]/t_to/to_account/signatory/t_person/last_name", func(r *Report) { r.Transactions[0].To.Person = &Person{FirstName: "A"} }},
		{"nolastalone", "report/transaction[1]/t_to/to_person/last_name", func(r *Report) {
			r.Transactions[0].To = Party{FundsCode: "K", Country: "AE", Person: &Person{FirstName: "A"}}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := base(t)
			c.mut(&r)
			_, err := Build(r)
			var f *FieldError
			if !errors.As(err, &f) || f.Path != c.path {
				t.Fatalf("err = %v, want path %s", err, c.path)
			}
		})
	}
	if _, err := Build(base(t)); err != nil {
		t.Fatalf("base invalid: %v", err)
	}
}

// TestPartyShape: a side's elements carry its direction, and it holds an
// account or a person, never both side by side: the person of an account is
// inside it (docs/design/goaml-export.md, "Checked against a public schema").
func TestPartyShape(t *testing.T) {
	r := base(t)
	r.Transactions[0].From.Person = &Person{FirstName: "Rashid", LastName: "Almaren"}
	r.Transactions[0].To = Party{FundsCode: "K", Country: "AE", Person: &Person{FirstName: "Zayna", LastName: "Qutayba"}}
	out, err := Build(r)
	if err != nil {
		t.Fatal(err)
	}
	var path, got []string
	dec := xml.NewDecoder(bytes.NewReader(out))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch e := tok.(type) {
		case xml.StartElement:
			path = append(path, e.Name.Local)
			if len(path) > 3 && path[1] == "transaction" {
				got = append(got, strings.Join(path[2:], "/"))
			}
		case xml.EndElement:
			path = path[:len(path)-1]
		}
	}
	const from, to = "t_from_my_client/", "t_to/"
	want := []string{from + "from_funds_code", from + "from_account", from + "from_account/institution_name",
		from + "from_account/swift", from + "from_account/account", from + "from_account/currency_code",
		from + "from_account/account_name", from + "from_account/iban", from + "from_account/client_number",
		from + "from_account/signatory", from + "from_account/signatory/t_person",
		from + "from_account/signatory/t_person/first_name", from + "from_account/signatory/t_person/last_name",
		from + "from_country",
		to + "to_funds_code", to + "to_person", to + "to_person/first_name", to + "to_person/last_name", to + "to_country"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

func TestFormatAmount(t *testing.T) {
	ok := map[int64]string{1: "0.01", 9: "0.09", 10: "0.10", 100: "1.00", 1050: "10.50",
		4_999_999: "49999.99", 999_999_999_999_999_999: "9999999999999999.99"}
	for in, want := range ok {
		got, err := FormatAmount(in)
		if err != nil || got != want {
			t.Errorf("%d: %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []int64{0, -1, 1_000_000_000_000_000_000, 9_223_372_036_854_775_807} {
		if _, err := FormatAmount(in); !errors.Is(err, ErrAmount) {
			t.Errorf("%d: err = %v", in, err)
		}
	}
}

func TestDatesDubaiNoSuffix(t *testing.T) {
	r := base(t)
	r.Transactions[0].Date = time.Date(2026, 3, 1, 22, 30, 5, 0, time.UTC) // 02:30:05 next day in UTC+4
	out, _ := Build(r)
	if !strings.Contains(string(out), "<date_transaction>2026-03-02T02:30:05</date_transaction>") {
		t.Errorf("date: %s", out)
	}
}

func alert() rules.Alert {
	return rules.Alert{ID: "A-1", Rule: "structuring", CustomerID: "c1", Reason: "Rule: 4 deposits below threshold."}
}

func evidence(t testing.TB) Evidence {
	r := base(t)
	return Evidence{Entity: Entity{RentityID: 1001}, ReportCode: "STR", Reference: "MZN-STR-0001",
		Narrative: "Analyst narrative.", Transactions: r.Transactions, Indicators: r.Indicators}
}

func TestLifecycle(t *testing.T) {
	if _, err := NewDraft(alert(), evidence(t), ""); !errors.Is(err, ErrNoDrafter) {
		t.Errorf("no drafter: %v", err)
	}
	d, err := NewDraft(alert(), evidence(t), "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d.Report.Reason, "Rule: 4 deposits") || !strings.Contains(d.Report.Reason, "Analyst narrative.") {
		t.Errorf("reason: %q", d.Report.Reason)
	}
	if _, err := d.Export(ts(20, 9, 0)); !errors.Is(err, ErrNotApproved) {
		t.Errorf("export before approval: %v", err)
	}
	if err := d.Approve("agent-1", ts(19, 9, 0)); !errors.Is(err, ErrSelfApproval) {
		t.Errorf("self approval: %v", err)
	}
	if err := d.Approve("", ts(19, 9, 0)); !errors.Is(err, ErrNoApprover) {
		t.Errorf("no approver: %v", err)
	}
	if _, err := d.Export(ts(20, 9, 0)); !errors.Is(err, ErrNotApproved) {
		t.Errorf("export after refused approvals: %v", err)
	}
	if err := d.Approve("officer-2", ts(19, 9, 0)); err != nil {
		t.Fatal(err)
	}
	if err := d.Approve("officer-3", ts(19, 10, 0)); !errors.Is(err, ErrNotDraft) || d.ApprovedBy != "officer-2" {
		t.Errorf("re-approval: %v by %s", err, d.ApprovedBy)
	}
	out, err := d.Export(ts(20, 9, 0))
	if err != nil || !strings.Contains(string(out), "<submission_date>2026-03-20T09:00:00</submission_date>") {
		t.Errorf("export: %v\n%s", err, out)
	}
}

func TestDraftValidatesEarlyAndCopiesInput(t *testing.T) {
	ev := evidence(t)
	ev.Indicators = nil
	if _, err := NewDraft(alert(), ev, "agent-1"); err == nil {
		t.Error("invalid draft accepted")
	}
	ev = evidence(t)
	d, _ := NewDraft(alert(), ev, "agent-1")
	ev.Transactions[0].Number = "CHANGED"
	if d.Report.Transactions[0].Number == "CHANGED" {
		t.Error("draft aliases caller slice")
	}
}

// TestAccountByReference: a party not yet resolved to an IBAN is written
// with its reference as the account and no iban element.
func TestAccountByReference(t *testing.T) {
	r := base(t)
	r.Transactions[0].To.Account = &Account{InstitutionName: "UNRESOLVED", Ref: "ext:9f2c", CurrencyCode: "AED"}
	out, err := Build(r)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "<account>ext:9f2c</account>") || strings.Count(s, "<iban>") != 1 {
		t.Fatalf("reference party:\n%s", s)
	}
}
