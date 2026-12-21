package rail_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

// withReader gives Mizan the read-only "recon" statement identity.
func withReader(parts *[]rail.Participant) {
	(*parts)[0].StatementReaders = []string{"recon"}
}

func (e *env) get(c *http.Client, path string) (int, []byte) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, e.url+path, nil)
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (e *env) wide(c *http.Client, query string) (iso20022.Statement, int) {
	e.t.Helper()
	code, b := e.get(c, "/v1/camt053?"+query)
	if code != http.StatusOK {
		return iso20022.Statement{}, code
	}
	st, err := iso20022.ParseStatement(b)
	if err != nil {
		e.t.Fatalf("camt.053: %v", err)
	}
	return st, code
}

// inbound has the other bank send to one of Mizan's IBANs.
func (e *env) inbound(minor int64, from, to string) iso20022.CreditTransfer {
	ct := e.transfer(minor, from, to)
	ct.Debtor.AgentBIC, ct.Creditor.AgentBIC = bicB, bicA
	body, err := iso20022.BuildCreditTransfer(ct)
	if err != nil {
		e.t.Fatal(err)
	}
	if code, msg := e.post(e.clientB, "/v1/pacs008", body); code != http.StatusAccepted {
		e.t.Fatalf("inbound = %d %s", code, msg)
	}
	return ct
}

func TestParticipantWideStatement(t *testing.T) {
	e := newEnv(t, withReader)
	recon := e.client(e.ca.Issue("recon"), 5*time.Second)
	mizanA, mizanB := mustIBAN(t, "1"), mustIBAN(t, "5") // two of Mizan's IBANs
	theirs := mustIBAN(t, "2")
	date := "2026-03-14"

	if _, code := e.wide(recon, "date="+date); code != http.StatusNotFound {
		t.Fatalf("no activity yet = %d, want 404", code)
	}

	out := e.transfer(10000, mizanA, theirs)
	e.submit(out)
	in1 := e.inbound(7000, mustIBAN(t, "3"), mizanA)
	in2 := e.inbound(2500, mustIBAN(t, "4"), mizanB) // an IBAN no statement was ever asked for
	eventually(t, "all settled", func() bool {
		return equal(e.a.statuses(t, out.UETR), "ACSC") && e.a.count("pacs.008") == 2
	})
	ret := iso20022.PaymentReturn{
		MessageID: "RET0002", CreatedAt: time.Now().UTC().Truncate(time.Second),
		SettlementMethod: iso20022.SettleCLRG, OriginalEndToEndID: out.EndToEndID, OriginalUETR: out.UETR,
		Amount: iso20022.Amount{Minor: 4000, Currency: "AED"}, ReasonCode: "AC04",
	}
	rb, _ := iso20022.BuildPaymentReturn(ret)
	if code, msg := e.post(e.clientB, "/v1/pacs004", rb); code != http.StatusAccepted {
		t.Fatalf("return = %d %s", code, msg)
	}

	// The read-only certificate and the payments certificate see the same.
	for name, c := range map[string]*http.Client{"recon": recon, "payments": e.clientA} {
		st, code := e.wide(c, "date="+date)
		if code != http.StatusOK {
			t.Fatalf("%s: participant statement = %d", name, code)
		}
		if st.AccountIBAN != "" || st.AccountOther != bicA || st.Currency != "AED" {
			t.Fatalf("%s: account = %q/%q %s, want the BIC", name, st.AccountIBAN, st.AccountOther, st.Currency)
		}
		got := map[string]iso20022.CreditDebit{}
		for _, en := range st.Entries {
			got[en.UETR+"/"+string(en.Indicator)] = en.Indicator
			if en.EndToEndID == "" || en.UETR == "" {
				t.Fatalf("%s: entry without references: %+v", name, en)
			}
		}
		// outbound debit, its partial return credit, and both inbounds: the
		// second inbound is to an IBAN nobody listed.
		for _, want := range []string{out.UETR + "/DBIT", out.UETR + "/CRDT", in1.UETR + "/CRDT", in2.UETR + "/CRDT"} {
			if _, ok := got[want]; !ok {
				t.Fatalf("%s: statement lacks %s: %+v", name, want, st.Entries)
			}
		}
		if len(st.Entries) != 4 {
			t.Fatalf("%s: %d entries, want 4", name, len(st.Entries))
		}
		if o, c := checkStatement(t, st); o != 0 || c != -10000+4000+7000+2500 {
			t.Fatalf("%s: opening %d closing %d", name, o, c)
		}
	}

	// Next business day: opening carries over, nothing booked.
	if code, b := e.ctl(http.MethodPut, "/businessdate", `{"date":"2026-03-15"}`); code != http.StatusOK {
		t.Fatalf("move date = %d %s", code, b)
	}
	st, code := e.wide(recon, "date=2026-03-15")
	if code != http.StatusOK || len(st.Entries) != 0 {
		t.Fatalf("next day = %d, %d entries", code, len(st.Entries))
	}
	if o, c := checkStatement(t, st); o != 3500 || c != 3500 {
		t.Fatalf("next day opening %d closing %d, want 3500", o, c)
	}
	// The other bank's participant-wide statement is its own.
	stB, code := e.wide(e.clientB, "date="+date)
	if code != http.StatusOK || stB.AccountOther != bicB {
		t.Fatalf("other bank = %d %q", code, stB.AccountOther)
	}
	if _, c := checkStatement(t, stB); c != 10000-4000-7000-2500 {
		t.Fatalf("other bank closing %d", c)
	}
	if _, code := e.wide(recon, "date=garbage"); code != http.StatusBadRequest {
		t.Fatalf("bad date = %d", code)
	}
}

func TestParticipantStatementCurrencies(t *testing.T) {
	e := newEnv(t, withReader)
	recon := e.client(e.ca.Issue("recon"), 5*time.Second)
	aed := e.transfer(100, mustIBAN(t, "1"), mustIBAN(t, "2"))
	usd := e.transfer(300, mustIBAN(t, "6"), mustIBAN(t, "2"))
	usd.Amount.Currency = "USD"
	e.submit(aed)
	e.submit(usd)
	eventually(t, "settled", func() bool {
		return equal(e.a.statuses(t, aed.UETR), "ACSC") && equal(e.a.statuses(t, usd.UETR), "ACSC")
	})
	if _, code := e.wide(recon, "date=2026-03-14"); code != http.StatusBadRequest {
		t.Fatalf("two currencies, none named = %d, want 400", code)
	}
	st, code := e.wide(recon, "date=2026-03-14&currency=USD")
	if code != http.StatusOK || st.Currency != "USD" || len(st.Entries) != 1 || st.Entries[0].UETR != usd.UETR {
		t.Fatalf("USD = %d %+v", code, st)
	}
	if _, code := e.wide(recon, "date=2026-03-14&currency=EUR"); code != http.StatusNotFound {
		t.Fatalf("EUR = %d, want 404", code)
	}
}

// The statement identity can read statements and do nothing else.
func TestStatementReaderIsReadOnly(t *testing.T) {
	e := newEnv(t, withReader)
	recon := e.client(e.ca.Issue("recon"), 5*time.Second)
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")
	ct := e.transfer(100, from, to)
	pacs008, _ := iso20022.BuildCreditTransfer(ct)
	pacs004, _ := iso20022.BuildPaymentReturn(iso20022.PaymentReturn{
		MessageID: "RET0003", CreatedAt: time.Now().UTC().Truncate(time.Second), SettlementMethod: iso20022.SettleCLRG,
		OriginalEndToEndID: ct.EndToEndID, OriginalUETR: ct.UETR, Amount: ct.Amount, ReasonCode: "AC04",
	})
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/pacs008"},
		{http.MethodPost, "/v1/pacs004"},
		{http.MethodPost, "/v1/camt053"},
		{http.MethodPut, "/v1/camt053"},
		{http.MethodDelete, "/v1/camt053"},
		{http.MethodGet, "/v1/pacs008"},
		{http.MethodGet, "/v1/anything-added-later"},
		{http.MethodGet, "/"},
	} {
		body := pacs008
		if c.path == "/v1/pacs004" {
			body = pacs004
		}
		req, _ := http.NewRequestWithContext(context.Background(), c.method, e.url+c.path, bytes.NewReader(body))
		resp, err := recon.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", c.method, c.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s as the statement reader = %d, want 403", c.method, c.path, resp.StatusCode)
		}
	}
	// Nothing was settled by any of that.
	time.Sleep(50 * time.Millisecond)
	if _, body := e.ctl(http.MethodGet, "/transfers", ""); strings.Contains(string(body), ct.UETR) {
		t.Fatalf("a read-only caller moved money: %s", body)
	}
	// The same payment through the participant's own certificate still works.
	if code := e.submit(ct); code != http.StatusAccepted {
		t.Fatalf("payments certificate submit = %d", code)
	}
	eventually(t, "settled", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC") })
	// The reader still reads: its own bank's accounts, per IBAN, and not another's.
	if st, code := e.statement(recon, from, "2026-03-14"); code != http.StatusOK || len(st.Entries) != 1 {
		t.Fatalf("reader per-account statement = %d %+v", code, st)
	}
	if _, code := e.statement(recon, to, "2026-03-14"); code != http.StatusForbidden {
		t.Fatalf("reader of another bank's account = %d, want 403", code)
	}
	// Without the reader configured, the name is not a participant at all.
	plain := newEnv(t, nil)
	if _, code := plain.wide(plain.client(plain.ca.Issue("recon"), 5*time.Second), "date=2026-03-14"); code != http.StatusForbidden {
		t.Fatalf("unconfigured reader = %d, want 403", code)
	}
}

func TestStatementReaderConfig(t *testing.T) {
	mk := func(mut func(*[]rail.Participant)) error {
		parts := []rail.Participant{{BIC: bicA, Name: "payments"}, {BIC: bicB, Name: "otherbank"}}
		mut(&parts)
		r, err := rail.New(rail.Config{Participants: parts})
		if err == nil {
			r.Close()
		}
		return err
	}
	for name, mut := range map[string]func(*[]rail.Participant){
		"reader is a participant": func(p *[]rail.Participant) { (*p)[0].StatementReaders = []string{"otherbank"} },
		"reader is its own bank":  func(p *[]rail.Participant) { (*p)[0].StatementReaders = []string{"payments"} },
		"reader of two banks": func(p *[]rail.Participant) {
			(*p)[0].StatementReaders = []string{"recon"}
			(*p)[1].StatementReaders = []string{"recon"}
		},
		"reader is not a service name": func(p *[]rail.Participant) { (*p)[0].StatementReaders = []string{"Not A Name"} },
	} {
		if err := mk(mut); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := mk(func(p *[]rail.Participant) { (*p)[0].StatementReaders = []string{"recon"} }); err != nil {
		t.Fatalf("valid reader: %v", err)
	}
}
