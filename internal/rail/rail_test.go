package rail_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

const (
	bicA = "MIZNAEA0XXX" // Mizan, the sender in most tests
	bicB = "FKRLAEA0XXX" // the other bank
)

func mustIBAN(t *testing.T, n string) string {
	t.Helper()
	i, err := iban.New("AE", "999", "000000000000000"+n)
	if err != nil {
		t.Fatal(err)
	}
	return i.Electronic()
}

// callbackBox is a participant's fake callback endpoint.
type callbackBox struct {
	mu     sync.Mutex
	bodies [][]byte
	kinds  []string
	srv    *httptest.Server
}

func (c *callbackBox) record(w http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	c.mu.Lock()
	c.bodies = append(c.bodies, b)
	c.kinds = append(c.kinds, req.Header.Get("X-Rail-Message"))
	c.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// statuses returns the pacs.002 statuses for a UETR, in arrival order.
func (c *callbackBox) statuses(t *testing.T, uetr string) []string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for i, k := range c.kinds {
		if k != "pacs.002" {
			continue
		}
		sr, err := iso20022.ParseStatusReport(c.bodies[i])
		if err != nil {
			t.Fatalf("callback pacs.002: %v", err)
		}
		if sr.OriginalUETR == uetr {
			s := string(sr.Status)
			if sr.ReasonCode != "" {
				s += ":" + sr.ReasonCode
			}
			out = append(out, s)
		}
	}
	return out
}

func (c *callbackBox) count(kind string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, k := range c.kinds {
		if k == kind {
			n++
		}
	}
	return n
}

type env struct {
	t        *testing.T
	rail     *rail.Rail
	url      string // rail mTLS API
	control  string
	a, b     *callbackBox
	clientA  *http.Client
	clientB  *http.Client
	stranger *http.Client
	ca       *mtlstest.CA
	date     time.Time
}

func newEnv(t *testing.T, mut func(*[]rail.Participant)) *env {
	t.Helper()
	ca := mtlstest.NewCA(t, "mizan-test-ca")
	railFiles := ca.Issue("simulators")
	e := &env{t: t, ca: ca, a: &callbackBox{}, b: &callbackBox{}, date: time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC)}

	start := func(box *callbackBox, name string) string {
		tcfg, err := mtls.ServerConfig(ca.Issue(name))
		if err != nil {
			t.Fatal(err)
		}
		box.srv = httptest.NewUnstartedServer(http.HandlerFunc(box.record))
		box.srv.TLS = tcfg
		box.srv.StartTLS()
		t.Cleanup(box.srv.Close)
		return box.srv.URL
	}
	parts := []rail.Participant{
		{BIC: bicA, Name: "payments", CallbackURL: start(e.a, "payments")},
		{BIC: bicB, Name: "otherbank", CallbackURL: start(e.b, "otherbank")},
	}
	// Certificates of the participants as callers (same names, same CA).
	if mut != nil {
		mut(&parts)
	}
	r, err := rail.New(rail.Config{
		Participants: parts, Seed: 1, TLS: railFiles, BusinessDate: e.date,
		OutOfOrderGap: 30 * time.Millisecond, HangMax: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	e.rail = r

	tcfg, err := mtls.ServerConfig(railFiles)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(r.Handler())
	srv.TLS = tcfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	e.url = srv.URL
	ctl := httptest.NewServer(r.ControlHandler())
	t.Cleanup(ctl.Close)
	e.control = ctl.URL

	e.clientA = e.client(ca.Issue("payments"), 5*time.Second)
	e.clientB = e.client(ca.Issue("otherbank"), 5*time.Second)
	e.stranger = e.client(ca.Issue("stranger"), 5*time.Second)
	return e
}

func (e *env) client(f mtls.Files, timeout time.Duration) *http.Client {
	tc, err := mtls.ClientConfig(f, "simulators")
	if err != nil {
		e.t.Fatal(err)
	}
	return &http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: tc}}
}

func (e *env) transfer(minor int64, from, to string) iso20022.CreditTransfer {
	e.t.Helper()
	u, err := iso20022.NewUETR()
	if err != nil {
		e.t.Fatal(err)
	}
	return iso20022.CreditTransfer{
		MessageID: "MSG" + u[:8], CreatedAt: time.Now().UTC().Truncate(time.Second),
		SettlementMethod: iso20022.SettleCLRG, EndToEndID: "E2E" + u[:8], UETR: u,
		Amount:   iso20022.Amount{Minor: minor, Currency: "AED"},
		Debtor:   iso20022.Party{Name: "Layla Example", IBAN: from, AgentBIC: bicA},
		Creditor: iso20022.Party{Name: "Omar Sample", IBAN: to, AgentBIC: bicB},
	}
}

func (e *env) post(c *http.Client, path string, body []byte, hdr ...string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, e.url+path, bytes.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatalf("POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (e *env) submit(ct iso20022.CreditTransfer, hdr ...string) int {
	e.t.Helper()
	body, err := iso20022.BuildCreditTransfer(ct)
	if err != nil {
		e.t.Fatal(err)
	}
	code, _ := e.post(e.clientA, "/v1/pacs008", body, hdr...)
	return code
}

func (e *env) statement(c *http.Client, account, date string) (iso20022.Statement, int) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, e.url+"/v1/camt053?account="+account+"&date="+date, nil)
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return iso20022.Statement{}, resp.StatusCode
	}
	st, err := iso20022.ParseStatement(b)
	if err != nil {
		e.t.Fatalf("camt.053: %v", err)
	}
	return st, resp.StatusCode
}

func (e *env) ctl(method, path, body string) (int, []byte) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), method, e.control+path, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (e *env) rule(json string) {
	e.t.Helper()
	if code, b := e.ctl(http.MethodPost, "/faults", json); code != http.StatusCreated {
		e.t.Fatalf("add rule %s: %d %s", json, code, b)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func equal(a []string, b ...string) bool { return slices.Equal(a, b) }

func (e *env) pacs008Request(body []byte) *http.Request {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, e.url+"/v1/pacs008", bytes.NewReader(body))
	return req
}

// checkStatement asserts opening + entries = closing and returns the closing
// balance, signed.
func checkStatement(t *testing.T, st iso20022.Statement) (opening, closing int64) {
	t.Helper()
	sign := func(b iso20022.Balance) int64 {
		if b.Indicator == iso20022.Debit {
			return -b.Amount.Minor
		}
		return b.Amount.Minor
	}
	var net int64
	for _, e := range st.Entries {
		if e.Indicator == iso20022.Debit {
			net -= e.Amount.Minor
		} else {
			net += e.Amount.Minor
		}
	}
	for _, b := range st.Balances {
		if b.Type == iso20022.BalanceOpening {
			opening = sign(b)
		} else {
			closing = sign(b)
		}
	}
	if opening+net != closing {
		t.Fatalf("opening %d + entries %d != closing %d", opening, net, closing)
	}
	return opening, closing
}

func TestSettlementDeliveryAndStatements(t *testing.T) {
	e := newEnv(t, nil)
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")
	ct1, ct2 := e.transfer(125050, from, to), e.transfer(4950, from, to)
	for _, ct := range []iso20022.CreditTransfer{ct1, ct2} {
		if code := e.submit(ct); code != http.StatusAccepted {
			t.Fatalf("submit = %d", code)
		}
	}
	eventually(t, "ACSC for both", func() bool {
		return equal(e.a.statuses(t, ct1.UETR), "ACSC") && equal(e.a.statuses(t, ct2.UETR), "ACSC")
	})
	eventually(t, "inbound pacs.008 at the receiving bank", func() bool { return e.b.count("pacs.008") == 2 })

	date := "2026-03-14"
	debit, code := e.statement(e.clientA, from, date)
	if code != http.StatusOK {
		t.Fatalf("statement = %d", code)
	}
	credit, _ := e.statement(e.clientB, to, date)
	if len(debit.Entries) != 2 || len(credit.Entries) != 2 {
		t.Fatalf("entries = %d and %d, want 2 each", len(debit.Entries), len(credit.Entries))
	}
	if o, c := checkStatement(t, debit); o != 0 || c != -130000 {
		t.Fatalf("debit side opening %d closing %d, want 0 and -130000", o, c)
	}
	if o, c := checkStatement(t, credit); o != 0 || c != 130000 {
		t.Fatalf("credit side opening %d closing %d, want 0 and 130000", o, c)
	}
	for _, en := range debit.Entries {
		if en.Indicator != iso20022.Debit || en.UETR == "" || en.EndToEndID == "" {
			t.Fatalf("entry = %+v", en)
		}
	}
	code2, body := e.ctl(http.MethodGet, "/positions", "")
	var pos map[string]map[string]int64
	if err := json.Unmarshal(body, &pos); err != nil || code2 != 200 || pos["MIZNAEA0"]["AED"] != -130000 || pos["FKRLAEA0"]["AED"] != 130000 {
		t.Fatalf("positions = %s", body)
	}
}

func TestBusinessDateStatementsAreReproducible(t *testing.T) {
	e := newEnv(t, nil)
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")
	e.submit(e.transfer(1000, from, to))
	eventually(t, "settled", func() bool { return e.b.count("pacs.008") == 1 })
	if code, b := e.ctl(http.MethodPut, "/businessdate", `{"date":"2026-03-15"}`); code != 200 {
		t.Fatalf("set date: %d %s", code, b)
	}
	if code, _ := e.ctl(http.MethodPut, "/businessdate", `{"date":"2026-03-01"}`); code != http.StatusConflict {
		t.Fatalf("backwards date = %d, want 409", code)
	}
	e.submit(e.transfer(250, from, to))
	eventually(t, "second settled", func() bool { return e.b.count("pacs.008") == 2 })

	d1, _ := e.statement(e.clientA, from, "2026-03-14")
	d2, _ := e.statement(e.clientA, from, "2026-03-15")
	_, close1 := checkStatement(t, d1)
	open2, close2 := checkStatement(t, d2)
	if open2 != close1 || close1 != -1000 || close2 != -1250 || len(d1.Entries) != 1 || len(d2.Entries) != 1 {
		t.Fatalf("day1 closing %d, day2 opening %d closing %d", close1, open2, close2)
	}
	again, _ := e.statement(e.clientA, from, "2026-03-14")
	if again.Balances[1].Amount.Minor != d1.Balances[1].Amount.Minor || len(again.Entries) != 1 {
		t.Fatal("a past day's statement changed")
	}
}

func TestDuplicateUETRIsIdempotent(t *testing.T) {
	e := newEnv(t, nil)
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")
	ct := e.transfer(5000, from, to)
	e.submit(ct)
	eventually(t, "ACSC", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC") })
	if code := e.submit(ct); code != http.StatusAccepted {
		t.Fatalf("resubmit = %d", code)
	}
	eventually(t, "the final status again", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC", "ACSC") })
	time.Sleep(50 * time.Millisecond)
	st, _ := e.statement(e.clientA, from, "2026-03-14")
	if len(st.Entries) != 1 || e.b.count("pacs.008") != 1 {
		t.Fatalf("entries = %d, inbound = %d: a UETR settled twice", len(st.Entries), e.b.count("pacs.008"))
	}
	changed := ct
	changed.Amount.Minor = 1
	if code := e.submit(changed); code != http.StatusConflict {
		t.Fatalf("same UETR, different amount = %d, want 409", code)
	}
}

func TestRejections(t *testing.T) {
	closed := mustIBAN(t, "9")
	e := newEnv(t, func(ps *[]rail.Participant) {
		(*ps)[1].Reject = map[string]string{closed: "AC04"}
		(*ps)[0].MaxAmount = 1_000_000
		(*ps)[0].DebitCap = 2_000_000
	})
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")

	cases := []struct {
		name string
		ct   iso20022.CreditTransfer
		want string
	}{
		{"closed account", e.transfer(100, from, closed), "RJCT:AC04"},
		{"over limit", e.transfer(1_000_001, from, to), "RJCT:AM02"},
		{"unknown bank", func() iso20022.CreditTransfer {
			c := e.transfer(100, from, to)
			c.Creditor.AgentBIC = "ZZZZAEA0XXX"
			return c
		}(), "RJCT:RC01"},
	}
	for _, tc := range cases {
		e.submit(tc.ct)
		eventually(t, tc.name, func() bool { return equal(e.a.statuses(t, tc.ct.UETR), tc.want) })
	}
	// The cap: three transfers of 900000 settle until the position would pass -2000000.
	for i := 0; i < 3; i++ {
		ct := e.transfer(900_000, from, to)
		e.submit(ct)
		want := "ACSC"
		if i == 2 {
			want = "RJCT:AM04"
		}
		eventually(t, "cap", func() bool { return equal(e.a.statuses(t, ct.UETR), want) })
	}
	st, _ := e.statement(e.clientA, from, "2026-03-14")
	if len(st.Entries) != 2 {
		t.Fatalf("entries = %d: rejected transfers must not appear on a statement", len(st.Entries))
	}
	checkStatement(t, st)
}

func TestFaultModes(t *testing.T) {
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")
	// One scenario per mode, each scoped to its own UETR.
	t.Run("fail", func(t *testing.T) {
		e := newEnv(t, nil)
		ct := e.transfer(100, from, to)
		e.rule(`{"mode":"fail","code":"AC01","uetr":"` + ct.UETR + `"}`)
		e.submit(ct)
		eventually(t, "RJCT", func() bool { return equal(e.a.statuses(t, ct.UETR), "RJCT:AC01") })
		if _, code := e.statement(e.clientA, from, "2026-03-14"); code != http.StatusNotFound {
			t.Fatalf("a failed transfer left activity on the statement (%d)", code)
		}
		assertApplied(t, e, "fail", 1)
	})
	t.Run("duplicate", func(t *testing.T) {
		e := newEnv(t, nil)
		ct := e.transfer(100, from, to)
		e.rule(`{"mode":"duplicate","uetr":"` + ct.UETR + `"}`)
		e.submit(ct)
		eventually(t, "two ACSC", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC", "ACSC") })
		st, _ := e.statement(e.clientA, from, "2026-03-14")
		if len(st.Entries) != 1 {
			t.Fatalf("entries = %d", len(st.Entries))
		}
		assertApplied(t, e, "duplicate", 1)
	})
	t.Run("out of order", func(t *testing.T) {
		e := newEnv(t, nil)
		ct := e.transfer(100, from, to)
		e.rule(`{"mode":"out_of_order","uetr":"` + ct.UETR + `"}`)
		e.submit(ct)
		eventually(t, "ACSC then PDNG", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC", "PDNG") })
		assertApplied(t, e, "out_of_order", 1)
	})
	t.Run("delay", func(t *testing.T) {
		e := newEnv(t, nil)
		ct := e.transfer(100, from, to)
		e.rule(`{"mode":"delay","delay":"250ms","uetr":"` + ct.UETR + `"}`)
		start := time.Now()
		e.submit(ct)
		eventually(t, "ACSC", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC") })
		if time.Since(start) < 250*time.Millisecond {
			t.Fatalf("answered after %v, want at least 250ms", time.Since(start))
		}
		assertApplied(t, e, "delay", 1)
	})
	t.Run("drop then resubmit", func(t *testing.T) {
		e := newEnv(t, nil)
		ct := e.transfer(100, from, to)
		e.rule(`{"mode":"drop","uetr":"` + ct.UETR + `","remaining":1}`)
		e.submit(ct)
		eventually(t, "dropped", func() bool { tx, _ := e.rail.Transfer(ct.UETR); return tx.State == rail.StateDropped })
		time.Sleep(50 * time.Millisecond)
		if n := len(e.a.statuses(t, ct.UETR)); n != 0 {
			t.Fatalf("a dropped transfer was answered %d times", n)
		}
		if _, code := e.statement(e.clientA, from, "2026-03-14"); code != http.StatusNotFound {
			t.Fatal("a dropped transfer settled")
		}
		e.submit(ct) // the one-shot rule is spent: this one goes through
		eventually(t, "ACSC after resubmit", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC") })
		assertApplied(t, e, "drop", 1)
	})
	t.Run("timeout settles silently", func(t *testing.T) {
		e := newEnv(t, nil)
		ct := e.transfer(100, from, to)
		e.rule(`{"mode":"timeout","uetr":"` + ct.UETR + `","remaining":1}`)
		body, _ := iso20022.BuildCreditTransfer(ct)
		short := e.client(e.ca.Issue("payments"), 300*time.Millisecond)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, e.url+"/v1/pacs008", bytes.NewReader(body))
		if resp, err := short.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("got an answer (%d), want the caller to time out", resp.StatusCode)
		}
		eventually(t, "settled behind the caller's back", func() bool { tx, _ := e.rail.Transfer(ct.UETR); return tx.State == rail.StateSettled })
		if n := len(e.a.statuses(t, ct.UETR)); n != 0 {
			t.Fatalf("pacs.002 delivered %d times for a timed-out request", n)
		}
		st, _ := e.statement(e.clientA, from, "2026-03-14")
		if len(st.Entries) != 1 {
			t.Fatal("the statement must show what settled")
		}
		// The recovery path: resubmit the same UETR and learn the outcome.
		e.submit(ct)
		eventually(t, "status after resubmit", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC") })
		st, _ = e.statement(e.clientA, from, "2026-03-14")
		if len(st.Entries) != 1 {
			t.Fatalf("entries = %d after recovery", len(st.Entries))
		}
		assertApplied(t, e, "timeout", 1)
	})
	t.Run("late ACSC", func(t *testing.T) {
		e := newEnv(t, nil)
		ct := e.transfer(100, from, to)
		e.rule(`{"mode":"late_acsc","delay":"400ms","uetr":"` + ct.UETR + `"}`)
		e.submit(ct)
		eventually(t, "settled", func() bool { tx, _ := e.rail.Transfer(ct.UETR); return tx.State == rail.StateSettled })
		if n := len(e.a.statuses(t, ct.UETR)); n != 0 {
			t.Fatalf("status arrived early (%d)", n)
		}
		eventually(t, "the late ACSC", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC") })
		assertApplied(t, e, "late_acsc", 1)
	})
	t.Run("per-request header", func(t *testing.T) {
		e := newEnv(t, nil)
		ct := e.transfer(100, from, to)
		e.submit(ct, rail.FaultHeader, "duplicate,fail:AC04")
		eventually(t, "two RJCT", func() bool { return equal(e.a.statuses(t, ct.UETR), "RJCT:AC04", "RJCT:AC04") })
		assertApplied(t, e, "duplicate", 1)
		if code := e.submit(e.transfer(1, from, to), rail.FaultHeader, "explode"); code != http.StatusBadRequest {
			t.Fatalf("bad fault header = %d", code)
		}
	})
}

func assertApplied(t *testing.T, e *env, mode string, want int) {
	t.Helper()
	code, b := e.ctl(http.MethodGet, "/faults", "")
	var s struct {
		Counters struct {
			Applied map[string]int `json:"applied"`
		} `json:"counters"`
	}
	if err := json.Unmarshal(b, &s); err != nil || code != 200 {
		t.Fatalf("GET /faults = %d %s", code, b)
	}
	if got := s.Counters.Applied[mode]; got != want {
		t.Fatalf("faults applied %q = %d, want %d (all: %v)", mode, got, want, s.Counters.Applied)
	}
}

func TestReturns(t *testing.T) {
	e := newEnv(t, nil)
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")
	ct := e.transfer(10000, from, to)
	e.submit(ct)
	eventually(t, "settled", func() bool { return equal(e.a.statuses(t, ct.UETR), "ACSC") })

	pr := iso20022.PaymentReturn{
		MessageID: "RET0001", CreatedAt: time.Now().UTC().Truncate(time.Second),
		SettlementMethod: iso20022.SettleCLRG, OriginalEndToEndID: ct.EndToEndID, OriginalUETR: ct.UETR,
		Amount: iso20022.Amount{Minor: 10000, Currency: "AED"}, ReasonCode: "AC04",
	}
	body, err := iso20022.BuildPaymentReturn(pr)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := e.post(e.clientA, "/v1/pacs004", body); code != http.StatusForbidden {
		t.Fatalf("return by the sender = %d, want 403", code)
	}
	for i := 0; i < 2; i++ { // the second is the same return again: posted once
		if code, msg := e.post(e.clientB, "/v1/pacs004", body); code != http.StatusAccepted {
			t.Fatalf("return = %d %s", code, msg)
		}
	}
	eventually(t, "pacs.004 at the original sender", func() bool { return e.a.count("pacs.004") >= 1 })
	time.Sleep(50 * time.Millisecond)
	if n := e.a.count("pacs.004"); n != 1 {
		t.Fatalf("pacs.004 delivered %d times", n)
	}
	st, _ := e.statement(e.clientA, from, "2026-03-14")
	if len(st.Entries) != 2 {
		t.Fatalf("entries = %d, want the debit and the return credit", len(st.Entries))
	}
	if _, c := checkStatement(t, st); c != 0 {
		t.Fatalf("closing = %d, want 0 after a full return", c)
	}
	// The control API shows the return and its reason.
	_, views := e.ctl(http.MethodGet, "/transfers", "")
	if !strings.Contains(string(views), `"returned_minor":10000`) || !strings.Contains(string(views), `"return_reason":"AC04"`) {
		t.Fatalf("control API: %s", views)
	}
	other := pr
	other.Amount.Minor = 5
	body, _ = iso20022.BuildPaymentReturn(other)
	if code, _ := e.post(e.clientB, "/v1/pacs004", body); code != http.StatusConflict {
		t.Fatalf("a different second return = %d, want 409", code)
	}
}

func TestAccessControl(t *testing.T) {
	e := newEnv(t, nil)
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")
	ct := e.transfer(100, from, to)
	body, _ := iso20022.BuildCreditTransfer(ct)

	// No client certificate: the handshake fails (TLS 1.3 reports it on first use).
	anon := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: func() *tls.Config {
		tc, _ := mtls.ClientConfig(e.ca.Issue("payments"), "simulators")
		tc.Certificates = nil
		return tc
	}()}}
	if resp, err := anon.Do(e.pacs008Request(body)); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("a client without a certificate got %d", resp.StatusCode)
	}
	if code, _ := e.post(e.stranger, "/v1/pacs008", body); code != http.StatusForbidden {
		t.Fatalf("a certificate that is not a participant's = %d, want 403", code)
	}
	// A participant cannot send as another bank.
	if code, _ := e.post(e.clientB, "/v1/pacs008", body); code != http.StatusForbidden {
		t.Fatalf("sending as another bank = %d, want 403", code)
	}
	// Nor read another bank's statements.
	e.submit(ct)
	eventually(t, "settled", func() bool { return e.b.count("pacs.008") == 1 })
	if _, code := e.statement(e.clientB, from, "2026-03-14"); code != http.StatusForbidden {
		t.Fatalf("reading another bank's statement = %d, want 403", code)
	}
	if _, code := e.statement(e.stranger, from, "2026-03-14"); code != http.StatusForbidden {
		t.Fatalf("stranger statement = %d, want 403", code)
	}
	// A client that does not trust the rail's CA refuses the rail.
	other := mtlstest.NewCA(t, "other-ca")
	bad := e.client(other.Issue("payments"), 3*time.Second)
	if resp, err := bad.Do(e.pacs008Request(body)); err == nil {
		_ = resp.Body.Close()
		t.Fatal("a client from another CA was served")
	}
	// Malformed XML is a 400 with no echo of the input.
	if code, msg := e.post(e.clientA, "/v1/pacs008", []byte("<Document>secret")); code != http.StatusBadRequest || strings.Contains(msg, "secret") {
		t.Fatalf("malformed = %d %q", code, msg)
	}
}

func TestControlRulesCRUD(t *testing.T) {
	e := newEnv(t, nil)
	if code, _ := e.ctl(http.MethodPost, "/faults", `{"mode":"explode"}`); code != http.StatusBadRequest {
		t.Fatalf("bad mode = %d", code)
	}
	if code, _ := e.ctl(http.MethodPost, "/faults", `{"mode":"fail","participant":"MIZNAEAAXXX"}`); code != http.StatusBadRequest {
		t.Fatalf("live BIC rule = %d", code)
	}
	e.rule(`{"mode":"delay","delay":"1ms","jitter":"2ms"}`)
	if code, _ := e.ctl(http.MethodDelete, "/faults?id=99", ""); code != http.StatusNotFound {
		t.Fatalf("delete unknown = %d", code)
	}
	if code, _ := e.ctl(http.MethodDelete, "/faults", ""); code != http.StatusNoContent {
		t.Fatalf("clear = %d", code)
	}
	if n := len(e.rail.Rules()); n != 0 {
		t.Fatalf("%d rules left", n)
	}
}

func TestSeedMakesFaultsRepeat(t *testing.T) {
	from, to := mustIBAN(t, "1"), mustIBAN(t, "2")
	run := func() string {
		e := newEnv(t, nil)
		e.rule(`{"mode":"fail","code":"AC04","probability":0.5}`)
		var out strings.Builder
		for i := 0; i < 12; i++ {
			ct := e.transfer(100, from, to)
			e.submit(ct)
			eventually(t, "answer", func() bool { return len(e.a.statuses(t, ct.UETR)) == 1 })
			out.WriteString(e.a.statuses(t, ct.UETR)[0][:1])
		}
		return out.String()
	}
	a, b := run(), run()
	if a != b || !strings.Contains(a, "R") || !strings.Contains(a, "A") {
		t.Fatalf("outcomes %s and %s: same seed must repeat, and 0.5 must produce both", a, b)
	}
}
