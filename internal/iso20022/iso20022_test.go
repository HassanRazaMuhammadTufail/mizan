package iso20022

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
)

var update = flag.Bool("update", false, "rewrite golden files")

// All data is synthetic. Names are invented; the BICs are fictional and not
// registered; IBANs are generated with the fictional bank codes 999 (Mizan)
// and 998.
const (
	// Fictional BICs. A location code ending in 0 marks a test and training
	// BIC, so these can never be a live institution.
	bicMizan = "MIZNAEA0XXX"
	bicOther = "FKRLAEA0XXX"
	uetr1    = "7b5a1c2e-3d4f-4a6b-8c7d-9e0f1a2b3c4d"
	uetr2    = "c1d2e3f4-a5b6-4c7d-9e8f-0a1b2c3d4e5f"
)

var ts = time.Date(2026, 3, 14, 9, 26, 53, 0, time.UTC)

func ibanOf(t testing.TB, bank, acct string) string {
	t.Helper()
	i, err := iban.New("AE", bank, acct)
	if err != nil {
		t.Fatal(err)
	}
	return i.Electronic()
}

func sampleTransfer(t testing.TB) CreditTransfer {
	return CreditTransfer{
		MessageID:        "MZN20260314000001",
		CreatedAt:        ts,
		SettlementMethod: SettleCLRG,
		InstructionID:    "INSTR0000000001",
		EndToEndID:       "E2E-INV-2026-0042",
		UETR:             uetr1,
		Amount:           Amount{Minor: 125050, Currency: "AED"},
		// The originator as Mizan sends it (FATF R.16): name, account and
		// the customer identification number.
		Debtor: Party{Name: "Layla Example", IBAN: ibanOf(t, iban.MizanBankCode, "0000000000000001"), AgentBIC: bicMizan,
			ID: PersonID{ID: "0190a5dcac96774bbccebb02099a8057", Scheme: "CUST", Issuer: bicMizan}},
		Creditor:       Party{Name: "Omar Sample Trading LLC", IBAN: ibanOf(t, "998", "0000000000000002"), AgentBIC: bicOther},
		RemittanceInfo: "Invoice 2026-0042",
	}
}

func sampleStatus() StatusReport {
	return StatusReport{
		MessageID: "RAIL20260314000001", CreatedAt: ts.Add(time.Second),
		OriginalMessageID: "MZN20260314000001", OriginalMessageName: "pacs.008.001.08",
		OriginalEndToEndID: "E2E-INV-2026-0042", OriginalUETR: uetr1,
		Status: StatusRJCT, ReasonCode: "AC04",
	}
}

func sampleReturn() PaymentReturn {
	return PaymentReturn{
		MessageID: "RAIL20260314000002", CreatedAt: ts.Add(time.Hour), SettlementMethod: SettleCLRG,
		ReturnID: "RTR0000000001", OriginalEndToEndID: "E2E-INV-2026-0042", OriginalUETR: uetr1,
		Amount: Amount{Minor: 125050, Currency: "AED"}, ReasonCode: "AC01",
	}
}

func sampleStatement(t testing.TB) Statement {
	d := time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC)
	return Statement{
		MessageID: "STMT20260314000001", CreatedAt: ts.Add(14 * time.Hour), StatementID: "STMT-2026-03-14",
		AccountIBAN: ibanOf(t, iban.MizanBankCode, "0000000000000001"), Currency: "AED",
		Balances: []Balance{
			{Type: BalanceOpening, Amount: Amount{Minor: 1000000, Currency: "AED"}, Indicator: Credit, Date: d},
			{Type: BalanceClosing, Amount: Amount{Minor: 874950, Currency: "AED"}, Indicator: Credit, Date: d},
		},
		Entries: []Entry{
			{Amount: Amount{Minor: 125050, Currency: "AED"}, Indicator: Debit, BookingDate: d, ValueDate: d, EndToEndID: "E2E-INV-2026-0042", UETR: uetr1},
			{Amount: Amount{Minor: 1, Currency: "AED"}, Indicator: Credit, BookingDate: d, ValueDate: d},
		},
	}
}

// codec bundles one message type for the table tests.
type codec struct {
	name   string
	golden string
	build  func(t testing.TB) ([]byte, error)
	// roundTrip parses, rebuilds and returns the rebuilt bytes.
	roundTrip func(b []byte) ([]byte, error)
	parse     func(b []byte) error
}

func codecs() []codec {
	return []codec{
		{"pacs008", "pacs008.golden.xml",
			func(t testing.TB) ([]byte, error) { return BuildCreditTransfer(sampleTransfer(t)) },
			func(b []byte) ([]byte, error) {
				m, err := ParseCreditTransfer(b)
				if err != nil {
					return nil, err
				}
				return BuildCreditTransfer(m)
			},
			func(b []byte) error { _, err := ParseCreditTransfer(b); return err }},
		{"pacs002", "pacs002.golden.xml",
			func(testing.TB) ([]byte, error) { return BuildStatusReport(sampleStatus()) },
			func(b []byte) ([]byte, error) {
				m, err := ParseStatusReport(b)
				if err != nil {
					return nil, err
				}
				return BuildStatusReport(m)
			},
			func(b []byte) error { _, err := ParseStatusReport(b); return err }},
		{"pacs004", "pacs004.golden.xml",
			func(testing.TB) ([]byte, error) { return BuildPaymentReturn(sampleReturn()) },
			func(b []byte) ([]byte, error) {
				m, err := ParsePaymentReturn(b)
				if err != nil {
					return nil, err
				}
				return BuildPaymentReturn(m)
			},
			func(b []byte) error { _, err := ParsePaymentReturn(b); return err }},
		{"camt053", "camt053.golden.xml",
			func(t testing.TB) ([]byte, error) { return BuildStatement(sampleStatement(t)) },
			func(b []byte) ([]byte, error) {
				m, err := ParseStatement(b)
				if err != nil {
					return nil, err
				}
				return BuildStatement(m)
			},
			func(b []byte) error { _, err := ParseStatement(b); return err }},
		{"camt053-participant", "camt053.participant.golden.xml",
			func(t testing.TB) ([]byte, error) { return BuildStatement(sampleParticipantStatement(t)) },
			func(b []byte) ([]byte, error) {
				m, err := ParseStatement(b)
				if err != nil {
					return nil, err
				}
				return BuildStatement(m)
			},
			func(b []byte) error { _, err := ParseStatement(b); return err }},
	}
}

// sampleParticipantStatement is a participant-wide statement: the account is
// the bank's BIC (Acct/Id/Othr/Id), not an IBAN.
func sampleParticipantStatement(t testing.TB) Statement {
	st := sampleStatement(t)
	st.AccountIBAN, st.AccountOther = "", "MIZNAEA0XXX"
	return st
}

func readGolden(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // fixed test fixture names
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestGolden(t *testing.T) {
	for _, c := range codecs() {
		t.Run(c.name, func(t *testing.T) {
			built, err := c.build(t)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", c.golden)
			if *update {
				if err := os.WriteFile(path, built, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want := readGolden(t, c.golden)
			if !bytes.Equal(built, want) {
				t.Fatalf("build differs from golden %s:\n%s", c.golden, built)
			}
			again, err := c.roundTrip(want)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(again, want) {
				t.Fatalf("parse then build differs from golden:\n%s", again)
			}
		})
	}
}

func TestRoundTripStructs(t *testing.T) {
	m := sampleTransfer(t)
	b, _ := BuildCreditTransfer(m)
	got, err := ParseCreditTransfer(b)
	if err != nil || !reflect.DeepEqual(got, m) {
		t.Fatalf("transfer: %v\n%+v\n%+v", err, got, m)
	}
	s := sampleStatus()
	b, _ = BuildStatusReport(s)
	gs, err := ParseStatusReport(b)
	if err != nil || gs != s {
		t.Fatalf("status: %v", err)
	}
	r := sampleReturn()
	b, _ = BuildPaymentReturn(r)
	gr, err := ParsePaymentReturn(b)
	if err != nil || gr != r {
		t.Fatalf("return: %v", err)
	}
	st := sampleStatement(t)
	b, _ = BuildStatement(st)
	gst, err := ParseStatement(b)
	if err != nil || !reflect.DeepEqual(gst, st) {
		t.Fatalf("statement: %v", err)
	}
}

func wantField(t *testing.T, err error, path string) {
	t.Helper()
	var fe *FieldError
	if !errors.As(err, &fe) {
		t.Fatalf("want FieldError at %s, got %v", path, err)
	}
	if fe.Path != path {
		t.Fatalf("path = %s, want %s (%s)", fe.Path, path, fe.Reason)
	}
}

func TestBuildRejects(t *testing.T) {
	tr := func(f func(*CreditTransfer)) func(t *testing.T) error {
		return func(t *testing.T) error {
			m := sampleTransfer(t)
			f(&m)
			_, err := BuildCreditTransfer(m)
			return err
		}
	}
	long36 := strings.Repeat("a", 36)
	cases := []struct {
		name string
		run  func(t *testing.T) error
		path string
	}{
		{"empty msgid", tr(func(m *CreditTransfer) { m.MessageID = "" }), p8Grp + "MsgId"},
		{"msgid 36", tr(func(m *CreditTransfer) { m.MessageID = long36 }), p8Grp + "MsgId"},
		{"msgid trailing space", tr(func(m *CreditTransfer) { m.MessageID = "abc " }), p8Grp + "MsgId"},
		{"msgid control char", tr(func(m *CreditTransfer) { m.MessageID = "a\x00b" }), p8Grp + "MsgId"},
		{"zero time", tr(func(m *CreditTransfer) { m.CreatedAt = time.Time{} }), p8Grp + "CreDtTm"},
		{"non UTC time", tr(func(m *CreditTransfer) { m.CreatedAt = ts.In(time.FixedZone("x", 3600)) }), p8Grp + "CreDtTm"},
		{"bad settlement", tr(func(m *CreditTransfer) { m.SettlementMethod = "XXXX" }), p8Grp + "SttlmInf/SttlmMtd"},
		{"no e2e", tr(func(m *CreditTransfer) { m.EndToEndID = "" }), p8Tx + "PmtId/EndToEndId"},
		{"uetr v1", tr(func(m *CreditTransfer) { m.UETR = "7b5a1c2e-3d4f-1a6b-8c7d-9e0f1a2b3c4d" }), p8Tx + "PmtId/UETR"},
		{"uetr upper", tr(func(m *CreditTransfer) { m.UETR = strings.ToUpper(uetr1) }), p8Tx + "PmtId/UETR"},
		{"zero amount", tr(func(m *CreditTransfer) { m.Amount.Minor = 0 }), p8Tx + "IntrBkSttlmAmt"},
		{"negative amount", tr(func(m *CreditTransfer) { m.Amount.Minor = -5 }), p8Tx + "IntrBkSttlmAmt"},
		{"19 digits", tr(func(m *CreditTransfer) { m.Amount.Minor = 1_000_000_000_000_000_000 }), p8Tx + "IntrBkSttlmAmt"},
		{"unknown ccy", tr(func(m *CreditTransfer) { m.Amount.Currency = "XXX" }), p8Tx + "IntrBkSttlmAmt/@Ccy"},
		{"no debtor name", tr(func(m *CreditTransfer) { m.Debtor.Name = "" }), p8Tx + "Dbtr/Nm"},
		{"name 141", tr(func(m *CreditTransfer) { m.Creditor.Name = strings.Repeat("n", 141) }), p8Tx + "Cdtr/Nm"},
		{"bad checksum iban", tr(func(m *CreditTransfer) { m.Debtor.IBAN = m.Debtor.IBAN[:22] + "0" }), p8Tx + "DbtrAcct/Id/IBAN"},
		{"spaced iban", tr(func(m *CreditTransfer) {
			m.Creditor.IBAN = iban.IBAN{}.String() + m.Creditor.IBAN[:4] + " " + m.Creditor.IBAN[4:]
		}), p8Tx + "CdtrAcct/Id/IBAN"},
		{"bad bic", tr(func(m *CreditTransfer) { m.Debtor.AgentBIC = "MIZN" }), p8Tx + "DbtrAgt/FinInstnId/BICFI"},
		{"lower bic", tr(func(m *CreditTransfer) { m.Creditor.AgentBIC = "fkrlaea2" }), p8Tx + "CdtrAgt/FinInstnId/BICFI"},
		{"remittance 141", tr(func(m *CreditTransfer) { m.RemittanceInfo = strings.Repeat("r", 141) }), p8Tx + "RmtInf/Ustrd"},
		{"person id 36", tr(func(m *CreditTransfer) { m.Debtor.ID.ID = long36 }), p8Tx + "Dbtr/Id/PrvtId/Othr/Id"},
		{"person id no id", tr(func(m *CreditTransfer) { m.Debtor.ID.ID = "" }), p8Tx + "Dbtr/Id/PrvtId/Othr/Id"},
		{"person id no scheme", tr(func(m *CreditTransfer) { m.Debtor.ID.Scheme = "" }), p8Tx + "Dbtr/Id/PrvtId/Othr/SchmeNm/Cd"},
		{"person id bad scheme", tr(func(m *CreditTransfer) { m.Debtor.ID.Scheme = "cust" }), p8Tx + "Dbtr/Id/PrvtId/Othr/SchmeNm/Cd"},
		{"person id issuer 36", tr(func(m *CreditTransfer) { m.Debtor.ID.Issuer = long36 }), p8Tx + "Dbtr/Id/PrvtId/Othr/Issr"},
		{"creditor person id", tr(func(m *CreditTransfer) { m.Creditor.ID = PersonID{ID: "x y "} }), p8Tx + "Cdtr/Id/PrvtId/Othr/Id"},
		{"status no reason", func(_ *testing.T) error {
			s := sampleStatus()
			s.ReasonCode = ""
			_, err := BuildStatusReport(s)
			return err
		}, p2Rsn},
		{"status bad code", func(_ *testing.T) error {
			s := sampleStatus()
			s.Status = "XXXX"
			_, err := BuildStatusReport(s)
			return err
		}, p2Tx + "TxSts"},
		{"status bad msg name", func(_ *testing.T) error {
			s := sampleStatus()
			s.OriginalMessageName = "pacs008"
			_, err := BuildStatusReport(s)
			return err
		}, p2Org + "OrgnlMsgNmId"},
		{"return bad reason", func(_ *testing.T) error {
			r := sampleReturn()
			r.ReasonCode = "ac04"
			_, err := BuildPaymentReturn(r)
			return err
		}, p4Tx + "RtrRsnInf/Rsn/Cd"},
		{"return zero JPY", func(_ *testing.T) error {
			r := sampleReturn()
			r.Amount = Amount{Minor: 0, Currency: "JPY"}
			_, err := BuildPaymentReturn(r)
			return err
		}, p4Tx + "RtrdIntrBkSttlmAmt"},
		{"stmt one balance", func(t *testing.T) error {
			s := sampleStatement(t)
			s.Balances = s.Balances[:1]
			_, err := BuildStatement(s)
			return err
		}, c53Stmt + "Bal"},
		{"stmt duplicate OPBD", func(t *testing.T) error {
			s := sampleStatement(t)
			s.Balances[1].Type = BalanceOpening
			_, err := BuildStatement(s)
			return err
		}, c53Stmt + "Bal[1]/Tp/CdOrPrtry/Cd"},
		{"stmt ccy mismatch", func(t *testing.T) error {
			s := sampleStatement(t)
			s.Entries[0].Amount.Currency = "USD"
			_, err := BuildStatement(s)
			return err
		}, c53Stmt + "Ntry[0]/Amt/@Ccy"},
		{"stmt bad indicator", func(t *testing.T) error {
			s := sampleStatement(t)
			s.Entries[1].Indicator = "CR"
			_, err := BuildStatement(s)
			return err
		}, c53Stmt + "Ntry[1]/CdtDbtInd"},
		{"stmt bad uetr", func(t *testing.T) error {
			s := sampleStatement(t)
			s.Entries[0].UETR = "nope"
			_, err := BuildStatement(s)
			return err
		}, c53Stmt + "Ntry[0]/NtryDtls/TxDtls/Refs/UETR"},
		{"stmt date with time", func(t *testing.T) error {
			s := sampleStatement(t)
			s.Entries[0].BookingDate = ts
			_, err := BuildStatement(s)
			return err
		}, c53Stmt + "Ntry[0]/BookgDt/Dt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { wantField(t, tc.run(t), tc.path) })
	}
}

// mutate replaces every occurrence of old, failing if it is absent.
func mutate(t *testing.T, src []byte, old, repl string) []byte {
	t.Helper()
	if !bytes.Contains(src, []byte(old)) {
		t.Fatalf("fixture lacks %q", old)
	}
	return bytes.ReplaceAll(src, []byte(old), []byte(repl))
}

func TestParseRejects(t *testing.T) {
	type tc struct {
		name, golden, old, repl, path string
	}
	g8 := "pacs008.golden.xml"
	cases := []tc{
		{"nbOfTxs", g8, "<NbOfTxs>1<", "<NbOfTxs>2<", p8Grp + "NbOfTxs"},
		{"chrgbr", g8, "<ChrgBr>SLEV<", "<ChrgBr>SHAR<", p8Tx + "ChrgBr"},
		{"missing msgid", g8, "<MsgId>MZN20260314000001</MsgId>", "", p8Grp + "MsgId"},
		{"datetime", g8, "2026-03-14T09:26:53Z", "2026-03-14 09:26:53", p8Grp + "CreDtTm"},
		{"amount 3 decimals", g8, ">1250.50<", ">1250.505<", p8Tx + "IntrBkSttlmAmt"},
		{"amount negative", g8, ">1250.50<", ">-1250.50<", p8Tx + "IntrBkSttlmAmt"},
		{"amount exponent", g8, ">1250.50<", ">1.25e3<", p8Tx + "IntrBkSttlmAmt"},
		{"amount 19 digits", g8, ">1250.50<", ">99999999999999999.99<", p8Tx + "IntrBkSttlmAmt"},
		{"ccy unknown", g8, `Ccy="AED"`, `Ccy="ZZZ"`, p8Tx + "IntrBkSttlmAmt/@Ccy"},
		{"ccy missing", g8, ` Ccy="AED"`, "", p8Tx + "IntrBkSttlmAmt/@Ccy"},
		{"uetr", g8, uetr1, "7b5a1c2e-3d4f-4a6b-0c7d-9e0f1a2b3c4d", p8Tx + "PmtId/UETR"},
		{"bic", g8, "<BICFI>MIZNAEA0XXX<", "<BICFI>MIZN<", p8Tx + "DbtrAgt/FinInstnId/BICFI"},
		{"iban", g8, "<IBAN>" + ibanOf(t, iban.MizanBankCode, "0000000000000001") + "<", "<IBAN>AE000000000000000000000<", p8Tx + "DbtrAcct/Id/IBAN"},
		{"name too long", g8, "Layla Example", strings.Repeat("x", 141), p8Tx + "Dbtr/Nm"},
		{"two txs", g8, "</CdtTrfTxInf>", "</CdtTrfTxInf><CdtTrfTxInf/>", p8Tx[:len(p8Tx)-1]},
		{"status sts", "pacs002.golden.xml", "<TxSts>RJCT<", "<TxSts>ACTC<", p2Tx + "TxSts"},
		{"status rjct no reason", "pacs002.golden.xml", "StsRsnInf", "Xsts", p2Rsn},
		{"status uetr", "pacs002.golden.xml", uetr1, "x", p2Tx + "OrgnlUETR"},
		{"return reason", "pacs004.golden.xml", "<Cd>AC01<", "<Cd>toolong<", p4Tx + "RtrRsnInf/Rsn/Cd"},
		{"return amount", "pacs004.golden.xml", ">1250.50<", ">0.00<", p4Tx + "RtrdIntrBkSttlmAmt"},
		{"camt status", "camt053.golden.xml", "<Cd>BOOK<", "<Cd>PDNG<", c53Stmt + "Ntry[0]/Sts/Cd"},
		{"camt date", "camt053.golden.xml", "2026-03-14</Dt>\n        </BookgDt>", "2026-02-30</Dt>\n        </BookgDt>", c53Stmt + "Ntry[0]/BookgDt/Dt"},
		{"camt bal type", "camt053.golden.xml", "<Cd>CLBD<", "<Cd>ITBD<", c53Stmt + "Bal[1]/Tp/CdOrPrtry/Cd"},
		{"camt ccy mismatch", "camt053.golden.xml", "<Ccy>AED</Ccy>", "<Ccy>USD</Ccy>", c53Stmt + "Bal[0]/Amt/@Ccy"},
	}
	// The golden amount is 1250.50 AED for pacs.008 and pacs.004.
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := readGolden(t, c.golden)
			var parse func([]byte) error
			for _, k := range codecs() {
				if k.golden == c.golden {
					parse = k.parse
				}
			}
			err := parse(mutate(t, src, c.old, c.repl))
			wantField(t, err, c.path)
			for _, secret := range []string{"Layla", "Omar", "AE07", ibanOf(t, iban.MizanBankCode, "0000000000000001")} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error echoes data: %v", err)
				}
			}
		})
	}
}

func TestStructuralRejects(t *testing.T) {
	g := readGolden(t, "pacs008.golden.xml")
	xxe := mutate(t, g, "<Document", `<!DOCTYPE d [<!ENTITY x SYSTEM "file:///etc/passwd">]><Document`)
	xxe = mutate(t, xxe, "<MsgId>MZN20260314000001", "<MsgId>&x;MZN")
	big := append(append([]byte{}, g...), bytes.Repeat([]byte(" "), MaxMessageSize)...)
	deep := []byte(`<Document xmlns="` + NamespacePacs008 + `">` + strings.Repeat("<a>", 40) + strings.Repeat("</a>", 40) + "</Document>")
	cases := []struct {
		name string
		in   []byte
		want error
	}{
		{"doctype", xxe, ErrDoctype},
		{"empty doctype", mutate(t, g, "<Document", "<!DOCTYPE Document><Document"), ErrDoctype},
		{"too large", big, ErrTooLarge},
		{"wrong version", mutate(t, g, "pacs.008.001.08", "pacs.008.001.09"), ErrNamespace},
		{"wrong message", bytes.ReplaceAll(g, []byte("pacs.008.001.08"), []byte("pacs.002.001.10")), ErrNamespace},
		{"no namespace", mutate(t, g, ` xmlns="`+NamespacePacs008+`"`, ""), ErrNamespace},
		{"foreign child ns", mutate(t, g, "<GrpHdr>", `<GrpHdr xmlns="urn:evil">`), ErrNamespace},
		{"truncated", g[:len(g)/2], ErrSyntax},
		{"not xml", []byte("hello"), ErrSyntax},
		{"empty", nil, ErrSyntax},
		{"two roots", append(append([]byte{}, g...), g[len(`<?xml version="1.0" encoding="UTF-8"?>`)+1:]...), ErrSyntax},
		{"deep", deep, ErrSyntax},
		{"undefined entity", mutate(t, g, "MZN20260314000001", "&x;"), ErrSyntax},
		{"other encoding", mutate(t, g, "UTF-8", "UTF-16"), ErrSyntax},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseCreditTransfer(c.in)
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

func TestAmounts(t *testing.T) {
	ok := []struct {
		minor int64
		ccy   string
		s     string
	}{
		{0, "AED", "0.00"}, {5, "AED", "0.05"}, {100, "AED", "1.00"}, {125050, "AED", "1250.50"},
		{1, "KWD", "0.001"}, {1234567, "BHD", "1234.567"}, {7, "JPY", "7"}, {0, "JPY", "0"},
		{999_999_999_999_999_999, "JPY", "999999999999999999"},
		{99_999_999_999_999_999, "AED", "999999999999999.99"},
	}
	for _, c := range ok {
		s, err := FormatAmount(c.minor, c.ccy)
		if err != nil || s != c.s {
			t.Fatalf("Format(%d %s) = %q, %v; want %q", c.minor, c.ccy, s, err, c.s)
		}
		m, err := ParseAmount(c.s, c.ccy)
		if err != nil || m != c.minor {
			t.Fatalf("Parse(%q %s) = %d, %v", c.s, c.ccy, m, err)
		}
	}
	if m, err := ParseAmount("10", "AED"); err != nil || m != 1000 {
		t.Fatalf("short fraction: %d %v", m, err)
	}
	if m, err := ParseAmount("10.5", "KWD"); err != nil || m != 10500 {
		t.Fatalf("short fraction: %d %v", m, err)
	}
	for _, c := range []struct {
		minor int64
		ccy   string
	}{
		{-1, "AED"}, {1, "ZZZ"}, {1, ""}, {1_000_000_000_000_000_000, "JPY"}, {1_000_000_000_000_000_000, "AED"},
	} {
		if _, err := FormatAmount(c.minor, c.ccy); err == nil {
			t.Fatalf("Format(%d %s) should fail", c.minor, c.ccy)
		}
	}
	for _, c := range []struct{ s, ccy string }{
		{"1.234", "AED"}, {"1.0", "JPY"}, {"1.", "AED"}, {".5", "AED"}, {"", "AED"}, {"-1.00", "AED"},
		{"+1.00", "AED"}, {"1e2", "AED"}, {" 1.00", "AED"}, {"1,00", "AED"}, {"1.00", "ZZZ"},
		{"12345678901234567.78", "AED"}, {"1.0.0", "AED"}, {"0x10", "AED"}, {"١.٠٠", "AED"},
	} {
		if _, err := ParseAmount(c.s, c.ccy); err == nil {
			t.Fatalf("Parse(%q %s) should fail", c.s, c.ccy)
		}
	}
}

func TestNewUETR(t *testing.T) {
	for i := 0; i < 50; i++ {
		u, err := NewUETR()
		if err != nil || checkUETR("x", u) != nil {
			t.Fatalf("bad UETR %q %v", u, err)
		}
	}
}

func TestFieldErrorFormat(t *testing.T) {
	err := fieldErr("A/B", "required")
	if err.Error() != "iso20022: A/B: required" {
		t.Fatal(err)
	}
}

func fuzzSeed(f *testing.F, name string) {
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // fixed test fixture names
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add([]byte(""))
	f.Add([]byte("<Document/>"))
}

func FuzzParseCreditTransfer(f *testing.F) {
	fuzzSeed(f, "pacs008.golden.xml")
	f.Fuzz(func(t *testing.T, in []byte) {
		m, err := ParseCreditTransfer(in)
		if err != nil {
			return
		}
		out, err := BuildCreditTransfer(m)
		if err != nil {
			t.Fatalf("parsed message does not rebuild: %v", err)
		}
		m2, err := ParseCreditTransfer(out)
		if err != nil || !reflect.DeepEqual(m, m2) {
			t.Fatalf("round trip changed message: %v", err)
		}
	})
}

func FuzzParseStatusReport(f *testing.F) {
	fuzzSeed(f, "pacs002.golden.xml")
	f.Fuzz(func(t *testing.T, in []byte) {
		m, err := ParseStatusReport(in)
		if err != nil {
			return
		}
		out, err := BuildStatusReport(m)
		if err != nil {
			t.Fatalf("parsed message does not rebuild: %v", err)
		}
		m2, err := ParseStatusReport(out)
		if err != nil || m != m2 {
			t.Fatalf("round trip changed message: %v", err)
		}
	})
}

func FuzzParsePaymentReturn(f *testing.F) {
	fuzzSeed(f, "pacs004.golden.xml")
	f.Fuzz(func(t *testing.T, in []byte) {
		m, err := ParsePaymentReturn(in)
		if err != nil {
			return
		}
		out, err := BuildPaymentReturn(m)
		if err != nil {
			t.Fatalf("parsed message does not rebuild: %v", err)
		}
		m2, err := ParsePaymentReturn(out)
		if err != nil || m != m2 {
			t.Fatalf("round trip changed message: %v", err)
		}
	})
}

func FuzzParseStatement(f *testing.F) {
	fuzzSeed(f, "camt053.golden.xml")
	f.Fuzz(func(t *testing.T, in []byte) {
		m, err := ParseStatement(in)
		if err != nil {
			return
		}
		out, err := BuildStatement(m)
		if err != nil {
			t.Fatalf("parsed message does not rebuild: %v", err)
		}
		m2, err := ParseStatement(out)
		if err != nil || !reflect.DeepEqual(m, m2) {
			t.Fatalf("round trip changed message: %v", err)
		}
	})
}

// TestPersonIDOtherForms: a sender's identification in a form Mizan does not
// model (an organisation id, a proprietary scheme) is dropped on parse, never
// a reason to refuse the message; a message without one has a zero ID.
func TestPersonIDOtherForms(t *testing.T) {
	g := readGolden(t, "pacs008.golden.xml")
	const cust = "<Cd>CUST</Cd>"
	cases := map[string][]byte{
		"proprietary scheme": mutate(t, g, cust, "<Prtry>MEMBER</Prtry>"),
		"lower-case code":    mutate(t, g, cust, "<Cd>cust</Cd>"),
		"none": func() []byte {
			b := g
			i, j := bytes.Index(b, []byte("<Id>\n          <PrvtId>")), bytes.Index(b, []byte("</PrvtId>"))
			if i < 0 || j < 0 {
				t.Fatal("golden has no debtor PrvtId")
			}
			end := j + len("</PrvtId>") + bytes.Index(b[j+len("</PrvtId>"):], []byte("</Id>")) + len("</Id>")
			return append(append([]byte{}, b[:i]...), b[end:]...)
		}(),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			m, err := ParseCreditTransfer(in)
			if err != nil {
				t.Fatal(err)
			}
			if !m.Debtor.ID.IsZero() || m.Debtor.Name != "Layla Example" {
				t.Fatalf("debtor = %+v", m.Debtor)
			}
		})
	}
}
