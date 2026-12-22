package cardnet_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cardnet"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

const (
	testPAN    = "4000001234567899"
	testExpiry = "2912"
)

// frame is one message the fake issuer received.
type frame struct {
	raw []byte
	msg *iso8583.Message
}

// fakeIssuer is an in-process issuer: a framed TCP listener and an HTTPS
// chargeback endpoint, both with mutual TLS under the name "cards".
type fakeIssuer struct {
	t    *testing.T
	addr string
	url  string

	mu          sync.Mutex
	frames      []frame
	notices     []cardnet.ChargebackNotice
	noticeRaw   []string
	answered    map[string]*iso8583.Message // dedupe cache by MTI+STAN+RRN+time
	authSeq     int
	dedupe      bool
	delay       time.Duration // before answering a 0100
	declineOver int64
	peers       []string
	traceparent []string // of each chargeback notice; "" when it had none
}

func newIssuer(t *testing.T, ca *mtlstest.CA) *fakeIssuer {
	t.Helper()
	fi := &fakeIssuer{t: t, answered: map[string]*iso8583.Message{}, dedupe: true, declineOver: 1_000_000}
	tcfg, err := mtls.ServerConfig(ca.Issue("cards"))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tcfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	fi.addr = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go fi.serve(c)
		}
	}()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(fi.chargeback))
	srv.TLS = tcfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	fi.url = srv.URL
	return fi
}

func (fi *fakeIssuer) chargeback(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var n cardnet.ChargebackNotice
	if r.URL.Path != "/v1/chargebacks" || json.Unmarshal(b, &n) != nil {
		http.Error(w, "bad", http.StatusBadRequest)
		return
	}
	fi.mu.Lock()
	fi.notices = append(fi.notices, n)
	fi.noticeRaw = append(fi.noticeRaw, string(b))
	fi.traceparent = append(fi.traceparent, r.Header.Get("Traceparent"))
	fi.mu.Unlock()
	w.WriteHeader(http.StatusAccepted)
}

func (fi *fakeIssuer) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	tc := c.(*tls.Conn)
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	if tc.HandshakeContext(context.Background()) != nil {
		return
	}
	peer, err := mtls.PeerName(tc.ConnectionState())
	if err != nil {
		return
	}
	fi.mu.Lock()
	fi.peers = append(fi.peers, peer)
	fi.mu.Unlock()
	if peer != "simulators" {
		return
	}
	raw, err := cardnet.ReadFrame(c)
	if err != nil {
		return
	}
	m, err := iso8583.Decode(raw)
	if err != nil {
		fi.t.Errorf("issuer got an undecodable frame: %v", err)
		return
	}
	fi.mu.Lock()
	fi.frames = append(fi.frames, frame{raw, m})
	fi.mu.Unlock()

	var resp *iso8583.Message
	switch m.MTI {
	case iso8583.MTIAuthRequest:
		if fi.delay > 0 {
			time.Sleep(fi.delay)
		}
		resp = fi.answer(m, func(r *iso8583.Message) {
			r.ResponseCode = iso8583.RespApproved
			if m.Amount > fi.declineOver {
				r.ResponseCode = iso8583.RespInsufficientFunds
				return
			}
			fi.authSeq++
			r.AuthCode = "A" + strings.Repeat("0", 4) + string(rune('0'+fi.authSeq%10))
		})
	case iso8583.MTIFinancialReq:
		resp = fi.answer(m, func(r *iso8583.Message) { r.ResponseCode = iso8583.RespApproved })
	case iso8583.MTIReversalRequest:
		resp = fi.answer(m, func(r *iso8583.Message) { r.ResponseCode = iso8583.RespApproved })
	}
	if resp == nil {
		return
	}
	out, err := iso8583.Encode(resp)
	if err != nil {
		fi.t.Errorf("issuer encode: %v", err)
		return
	}
	_ = cardnet.WriteFrame(c, out)
}

func (fi *fakeIssuer) answer(m *iso8583.Message, fill func(*iso8583.Message)) *iso8583.Message {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	key := m.MTI + m.STAN + m.RRN + m.TransmissionDateTime
	if prev, ok := fi.answered[key]; ok && fi.dedupe {
		return prev
	}
	mti := map[string]string{iso8583.MTIAuthRequest: iso8583.MTIAuthResponse, iso8583.MTIFinancialReq: iso8583.MTIFinancialResp, iso8583.MTIReversalRequest: iso8583.MTIReversalResp}[m.MTI]
	r := &iso8583.Message{
		MTI: mti, ProcessingCode: m.ProcessingCode, Amount: m.Amount, TransmissionDateTime: m.TransmissionDateTime,
		STAN: m.STAN, AcquirerID: m.AcquirerID, RRN: m.RRN, TerminalID: m.TerminalID, Currency: m.Currency,
	}
	fill(r)
	fi.answered[key] = r
	return r
}

func (fi *fakeIssuer) seen() []frame {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	return append([]frame(nil), fi.frames...)
}

func (fi *fakeIssuer) mtis() []string {
	var out []string
	for _, f := range fi.seen() {
		out = append(out, f.msg.MTI)
	}
	return out
}

func (fi *fakeIssuer) ofType(mti string) []frame {
	var out []frame
	for _, f := range fi.seen() {
		if f.msg.MTI == mti {
			out = append(out, f)
		}
	}
	return out
}

type env struct {
	t      *testing.T
	ca     *mtlstest.CA
	issuer *fakeIssuer
	net    *cardnet.Network
	ctl    string
	logs   *bytes.Buffer
}

type opts struct {
	timeout time.Duration
	standIn int64
	reverse bool
	seed    int64
	tracing *otel.Provider
}

func newEnv(t *testing.T, o opts) *env {
	t.Helper()
	ca := mtlstest.NewCA(t, "mizan-test-ca")
	fi := newIssuer(t, ca)
	return newEnvWith(t, ca, fi, ca.Issue("simulators"), o)
}

func newEnvWith(t *testing.T, ca *mtlstest.CA, fi *fakeIssuer, simFiles mtls.Files, o opts) *env {
	t.Helper()
	if o.timeout == 0 {
		o.timeout = 2 * time.Second
	}
	if o.seed == 0 {
		o.seed = 1
	}
	logs := &bytes.Buffer{}
	n, err := cardnet.New(cardnet.Config{
		IssuerAddr: fi.addr, IssuerName: "cards", NotifyURL: fi.url, TLS: simFiles, Seed: o.seed,
		BusinessDate: time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC), Timeout: o.timeout,
		StandInLimit: o.standIn, ReverseOnTimeout: o.reverse, Tracing: o.tracing,
		Logger: slog.New(slog.NewJSONHandler(&syncWriter{w: logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	srv := httptest.NewServer(n.ControlHandler())
	t.Cleanup(srv.Close)
	return &env{t: t, ca: ca, issuer: fi, net: n, ctl: srv.URL, logs: logs}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (e *env) call(method, path, body string) (int, []byte) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), method, e.ctl+path, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (e *env) must(method, path, body string, want int) []byte {
	e.t.Helper()
	code, b := e.call(method, path, body)
	if code != want {
		e.t.Fatalf("%s %s = %d %s, want %d", method, path, code, b, want)
	}
	return b
}

func (e *env) card(token string) {
	e.t.Helper()
	e.must("POST", "/cards", `{"token":"`+token+`","pan":"`+testPAN+`","expiry":"`+testExpiry+`"}`, 201)
}

func (e *env) view(b []byte) cardnet.AuthView {
	e.t.Helper()
	var v cardnet.AuthView
	if err := json.Unmarshal(b, &v); err != nil {
		e.t.Fatalf("view: %v: %s", err, b)
	}
	return v
}

func (e *env) auth(token string, amount int64, extra string) cardnet.AuthView {
	e.t.Helper()
	body := `{"token":"` + token + `","merchant_id":"MERCH0001","amount_minor":` + itoa(amount) + extra + `}`
	return e.view(e.must("POST", "/authorisations", body, 201))
}

func (e *env) op(id, path, body string, want int) cardnet.AuthView {
	e.t.Helper()
	b := e.must("POST", "/authorisations/"+id+"/"+path, body, want)
	if want >= 300 {
		return cardnet.AuthView{}
	}
	return e.view(b)
}

func (e *env) amount(id, path string, amount int64, want int) cardnet.AuthView {
	e.t.Helper()
	return e.op(id, path, `{"amount_minor":`+itoa(amount)+`}`, want)
}

func (e *env) rule(body string) { e.t.Helper(); e.must("POST", "/faults", body, 201) }

func (e *env) stats() cardnet.Stats {
	e.t.Helper()
	var s cardnet.Stats
	if err := json.Unmarshal(e.must("GET", "/faults", "", 200), &s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func eq[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func equalStrings(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// TestCardJourney runs authorise, two partial captures, a reversal of the
// rest, a refund and a chargeback, asserting on the frames the issuer saw.
func TestCardJourney(t *testing.T) {
	e := newEnv(t, opts{})
	e.card("tok_visa_1")

	a := e.auth("tok_visa_1", 10000, "")
	eq(t, "state", a.State, cardnet.StateApproved)
	eq(t, "pan masked", a.PANMasked, "400000******7899")
	eq(t, "expires", a.ExpiresOn, "2026-03-21")

	auth := e.issuer.ofType(iso8583.MTIAuthRequest)
	if len(auth) != 1 {
		t.Fatalf("0100s = %d", len(auth))
	}
	m := auth[0].msg
	eq(t, "F2 on the wire", m.PAN.Reveal(), testPAN)
	eq(t, "F3", m.ProcessingCode, "000000")
	eq(t, "F4", m.Amount, int64(10000))
	eq(t, "F49", m.Currency, "784")
	eq(t, "F42", m.MerchantID, "MERCH0001")
	eq(t, "F7 date", m.TransmissionDateTime[:4], "0314")
	eq(t, "auth code", a.AuthCode, "A00001")
	wantF90 := iso8583.NewOriginalData(m)

	c1 := e.amount(a.ID, "captures", 6000, 201)
	c2 := e.amount(a.ID, "captures", 3000, 201)
	eq(t, "captured", c2.Captured, int64(9000))
	eq(t, "captures", len(c1.Captures), 1)
	e.amount(a.ID, "captures", 2000, 409) // 11000 > 10000: refused by the network
	caps := e.issuer.ofType(iso8583.MTIFinancialAdvice)
	if len(caps) != 2 {
		t.Fatalf("0220s = %d", len(caps))
	}
	for i, want := range []int64{6000, 3000} {
		cm := caps[i].msg
		eq(t, "capture amount", cm.Amount, want)
		eq(t, "capture F90", cm.OriginalData, wantF90)
		eq(t, "capture F38", cm.AuthCode, a.AuthCode)
		eq(t, "capture RRN", cm.RRN, m.RRN)
		eq(t, "capture F3", cm.ProcessingCode, "000000")
	}
	if caps[0].msg.STAN == caps[1].msg.STAN || caps[0].msg.STAN == m.STAN {
		t.Errorf("captures must have their own STANs: %s %s %s", m.STAN, caps[0].msg.STAN, caps[1].msg.STAN)
	}

	// Release the 1000 the partial captures left.
	r := e.op(a.ID, "reversal", `{}`, 201)
	eq(t, "reversed", r.Reversed, int64(1000))
	rev := e.issuer.ofType(iso8583.MTIReversalRequest)
	if len(rev) != 1 {
		t.Fatalf("0400s = %d", len(rev))
	}
	eq(t, "0400 amount", rev[0].msg.Amount, int64(1000))
	eq(t, "0400 F90", rev[0].msg.OriginalData, wantF90)
	e.amount(a.ID, "reversal", 1, 409)

	f := e.amount(a.ID, "refunds", 2500, 201)
	eq(t, "refunded", f.Refunded, int64(2500))
	e.amount(a.ID, "refunds", 6501, 409) // only 6500 captured and unrefunded
	rf := e.issuer.ofType(iso8583.MTIFinancialReq)
	if len(rf) != 1 {
		t.Fatalf("0200s = %d", len(rf))
	}
	eq(t, "refund F3", rf[0].msg.ProcessingCode, "200000")
	eq(t, "refund F4", rf[0].msg.Amount, int64(2500))
	eq(t, "refund F90", rf[0].msg.OriginalData, wantF90)
	if rf[0].msg.RRN == m.RRN {
		t.Error("a refund is its own transaction and needs its own RRN")
	}

	cb := e.op(a.ID, "chargebacks", `{"amount_minor":3500,"reason":"fraud"}`, 201)
	eq(t, "charged back", cb.ChargedBack, int64(3500))
	e.op(a.ID, "chargebacks", `{"amount_minor":3001,"reason":"fraud"}`, 409) // 9000-2500-3500 = 3000 left
	e.op(a.ID, "chargebacks", `{"amount_minor":1,"reason":"made_up"}`, 400)
	if len(e.issuer.notices) != 1 {
		t.Fatalf("notices = %d", len(e.issuer.notices))
	}
	n := e.issuer.notices[0]
	eq(t, "notice stan", n.OriginalSTAN, m.STAN)
	eq(t, "notice rrn", n.OriginalRRN, m.RRN)
	eq(t, "notice auth code", n.AuthCode, a.AuthCode)
	eq(t, "notice amount", n.Amount, int64(3500))
	eq(t, "notice reason", n.Reason, "fraud")
	eq(t, "notice pan", n.PANMasked, "400000******7899")

	equalStrings(t, "issuer MTIs", e.issuer.mtis(), "0100", "0220", "0220", "0400", "0200")
	for _, p := range e.issuer.peers {
		eq(t, "peer", p, "simulators")
	}

	var msgs []cardnet.MessageRecord
	if err := json.Unmarshal(e.must("GET", "/messages", "", 200), &msgs); err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, r := range msgs {
		seq = append(seq, r.Direction[:2]+":"+r.MTI)
	}
	equalStrings(t, "network message log", seq,
		"to:0100", "fr:0110", "to:0220", "to:0220", "to:0400", "fr:0410", "to:0200", "fr:0210")
	s := e.stats()
	eq(t, "0100 sent", s.Counters.Messages["0100 sent"], 1)
	eq(t, "0220 sent", s.Counters.Messages["0220 sent"], 2)
}

func TestDeclinedAndUnknown(t *testing.T) {
	e := newEnv(t, opts{})
	e.card("tok_visa_1")
	a := e.auth("tok_visa_1", 2_000_000, "")
	eq(t, "state", a.State, cardnet.StateDeclined)
	eq(t, "code", a.ResponseCode, "51")
	e.amount(a.ID, "captures", 100, 409)
	e.must("POST", "/authorisations", `{"token":"nope","merchant_id":"M","amount_minor":1}`, 404)
	e.must("POST", "/authorisations", `{"token":"tok_visa_1","merchant_id":"M","amount_minor":0}`, 400)
	e.must("POST", "/authorisations", `{"token":"tok_visa_1","merchant_id":"M","amount_minor":1,"currency":"999"}`, 400)
	e.must("GET", "/authorisations/nope", "", 404)
	e.amount("nope", "captures", 1, 404)
}

func TestExpiryAndCaptureAfterExpiry(t *testing.T) {
	e := newEnv(t, opts{})
	e.card("tok_visa_1")
	a := e.auth("tok_visa_1", 5000, `,"validity_days":2`)
	eq(t, "expires", a.ExpiresOn, "2026-03-16")
	e.must("PUT", "/businessdate", `{"date":"2026-03-16"}`, 200)
	e.amount(a.ID, "captures", 1000, 201) // last valid day
	e.must("PUT", "/businessdate", `{"date":"2026-03-17"}`, 200)
	e.must("PUT", "/businessdate", `{"date":"2026-03-10"}`, 409)
	got := e.view(e.must("GET", "/authorisations/"+a.ID, "", 200))
	if !got.Expired {
		t.Error("authorisation should be expired")
	}
	e.amount(a.ID, "captures", 1000, 409)
	eq(t, "0220s sent", len(e.issuer.ofType(iso8583.MTIFinancialAdvice)), 1)

	e.rule(`{"mode":"capture_after_expiry","auth_id":"` + a.ID + `","count":1}`)
	e.amount(a.ID, "captures", 1000, 201)
	eq(t, "0220s sent", len(e.issuer.ofType(iso8583.MTIFinancialAdvice)), 2)
	eq(t, "fault counted", e.stats().Counters.Applied[cardnet.ModeCaptureAfterExpiry], 1)
	e.amount(a.ID, "captures", 1000, 409) // the rule had count 1
	// A refund after expiry is fine: the money was captured.
	e.amount(a.ID, "refunds", 500, 201)
}

func TestIssuerTimeoutStandIn(t *testing.T) {
	t.Run("late issuer, approved in stand-in", func(t *testing.T) {
		e := newEnv(t, opts{timeout: 150 * time.Millisecond, standIn: 5000})
		e.issuer.delay = 700 * time.Millisecond
		e.card("tok_visa_1")
		a := e.auth("tok_visa_1", 4000, "")
		eq(t, "state", a.State, cardnet.StateApproved)
		eq(t, "stand in", a.StandIn, true)
		eq(t, "code", a.ResponseCode, "00")
		if !strings.HasPrefix(a.AuthCode, "S") {
			t.Errorf("stand-in auth code = %q", a.AuthCode)
		}
		advice := e.issuer.ofType(iso8583.MTIAuthAdvice)
		if len(advice) != 1 {
			t.Fatalf("0120s = %d", len(advice))
		}
		eq(t, "advice F39", advice[0].msg.ResponseCode, "00")
		eq(t, "advice F38", advice[0].msg.AuthCode, a.AuthCode)
		eq(t, "advice STAN is the 0100's", advice[0].msg.STAN, a.STAN)
		c := e.stats().Counters
		eq(t, "timeouts", c.Timeouts, 1)
		eq(t, "stand-ins", c.StandIns, 1)
		eq(t, "0400s", len(e.issuer.ofType(iso8583.MTIReversalRequest)), 0)
		// the stand-in approval can be captured
		e.amount(a.ID, "captures", 4000, 201)
	})
	t.Run("over the limit is declined", func(t *testing.T) {
		e := newEnv(t, opts{timeout: 150 * time.Millisecond, standIn: 5000})
		e.issuer.delay = 700 * time.Millisecond
		e.card("tok_visa_1")
		a := e.auth("tok_visa_1", 5001, "")
		eq(t, "state", a.State, cardnet.StateDeclined)
		eq(t, "code", a.ResponseCode, "05")
		eq(t, "advice F39", e.issuer.ofType(iso8583.MTIAuthAdvice)[0].msg.ResponseCode, "05")
	})
	t.Run("reversal after stand-in when configured", func(t *testing.T) {
		e := newEnv(t, opts{timeout: 150 * time.Millisecond, standIn: 5000, reverse: true})
		e.issuer.delay = 700 * time.Millisecond
		e.card("tok_visa_1")
		a := e.auth("tok_visa_1", 4000, "")
		eq(t, "state", a.State, cardnet.StateReversed)
		time.Sleep(900 * time.Millisecond) // let the issuer's slow 0100 handler finish
		equalStrings(t, "issuer MTIs", e.issuer.mtis(), "0100", "0120", "0400")
		rev := e.issuer.ofType(iso8583.MTIReversalRequest)[0].msg
		eq(t, "0400 F90", rev.OriginalData, iso8583.NewOriginalData(e.issuer.ofType(iso8583.MTIAuthRequest)[0].msg))
		eq(t, "0400 amount", rev.Amount, int64(4000))
	})
	t.Run("settings change at run time", func(t *testing.T) {
		e := newEnv(t, opts{})
		e.must("PUT", "/settings", `{"timeout_ms":120,"standin_limit_minor":9000,"reverse_on_timeout":true}`, 200)
		var s cardnet.Settings
		_ = json.Unmarshal(e.must("GET", "/settings", "", 200), &s)
		eq(t, "timeout", s.TimeoutMS, int64(120))
		e.must("PUT", "/settings", `{"timeout_ms":-1}`, 400)
	})
	t.Run("issuer_timeout fault", func(t *testing.T) {
		e := newEnv(t, opts{standIn: 10000})
		e.card("tok_visa_1")
		e.rule(`{"mode":"issuer_timeout","count":1}`)
		a := e.auth("tok_visa_1", 4000, "")
		eq(t, "stand in", a.StandIn, true)
		b := e.auth("tok_visa_1", 4000, "")
		eq(t, "next one is answered", b.StandIn, false)
		eq(t, "fault counted", e.stats().Counters.Applied[cardnet.ModeIssuerTimeout], 1)
		eq(t, "0120s", len(e.issuer.ofType(iso8583.MTIAuthAdvice)), 1)
	})
}

func TestDuplicateAuth(t *testing.T) {
	t.Run("issuer dedupes", func(t *testing.T) {
		e := newEnv(t, opts{})
		e.card("tok_visa_1")
		e.rule(`{"mode":"duplicate_auth","count":1}`)
		a := e.auth("tok_visa_1", 4000, "")
		frames := e.issuer.ofType(iso8583.MTIAuthRequest)
		if len(frames) != 2 {
			t.Fatalf("0100s = %d, want the same frame twice", len(frames))
		}
		if !bytes.Equal(frames[0].raw, frames[1].raw) {
			t.Error("duplicate is not byte-identical")
		}
		eq(t, "fault counted", e.stats().Counters.Applied[cardnet.ModeDuplicateAuth], 1)
		eq(t, "mismatch", e.stats().Counters.DuplicateMismatch, 0)
		eq(t, "one authorisation", len(e.view(e.must("GET", "/authorisations/"+a.ID, "", 200)).ID) > 0, true)
		var all []cardnet.AuthView
		_ = json.Unmarshal(e.must("GET", "/authorisations", "", 200), &all)
		eq(t, "authorisations", len(all), 1)
	})
	t.Run("issuer that does not dedupe is caught", func(t *testing.T) {
		e := newEnv(t, opts{})
		e.issuer.dedupe = false
		e.card("tok_visa_1")
		e.rule(`{"mode":"duplicate_auth","count":1}`)
		e.auth("tok_visa_1", 4000, "")
		eq(t, "mismatch", e.stats().Counters.DuplicateMismatch, 1)
	})
}

func TestDuplicateCapture(t *testing.T) {
	e := newEnv(t, opts{})
	e.card("tok_visa_1")
	a := e.auth("tok_visa_1", 4000, "")
	e.rule(`{"mode":"duplicate_capture","auth_id":"` + a.ID + `","count":1}`)
	v := e.amount(a.ID, "captures", 1500, 201)
	frames := e.issuer.ofType(iso8583.MTIFinancialAdvice)
	if len(frames) != 2 || !bytes.Equal(frames[0].raw, frames[1].raw) {
		t.Fatalf("want two identical 0220 frames, got %d", len(frames))
	}
	eq(t, "network counts one capture", v.Captured, int64(1500))
	eq(t, "fault counted", e.stats().Counters.Applied[cardnet.ModeDuplicateCapture], 1)
	e.amount(a.ID, "captures", 1500, 201) // a later, different capture is not duplicated
	eq(t, "0220s", len(e.issuer.ofType(iso8583.MTIFinancialAdvice)), 3)
}

func TestCaptureBeforeAuth(t *testing.T) {
	e := newEnv(t, opts{})
	e.card("tok_visa_1")
	e.rule(`{"mode":"capture_before_auth","count":1}`)
	a := e.auth("tok_visa_1", 4000, "")
	eq(t, "state", a.State, cardnet.StateDeferred)
	eq(t, "issuer has seen nothing", len(e.issuer.seen()), 0)
	e.amount(a.ID, "captures", 4000, 201)
	equalStrings(t, "issuer MTIs", e.issuer.mtis(), "0220")
	cm := e.issuer.ofType(iso8583.MTIFinancialAdvice)[0].msg
	eq(t, "F90 names a 0100", cm.OriginalData[:4], "0100")

	r := e.op(a.ID, "release", ``, 200)
	eq(t, "state", r.State, cardnet.StateApproved)
	equalStrings(t, "issuer MTIs", e.issuer.mtis(), "0220", "0100")
	eq(t, "0100 matches the capture's F90", iso8583.NewOriginalData(e.issuer.ofType(iso8583.MTIAuthRequest)[0].msg), cm.OriginalData)
	e.op(a.ID, "release", ``, 409)
	eq(t, "fault counted", e.stats().Counters.Applied[cardnet.ModeCaptureBeforeAuth], 1)
}

func TestReversalRacesCapture(t *testing.T) {
	for _, tc := range []struct {
		order string
		want  []string
	}{
		{"reversal_first", []string{"0100", "0400", "0220"}},
		{"capture_first", []string{"0100", "0220", "0400"}},
	} {
		t.Run(tc.order, func(t *testing.T) {
			e := newEnv(t, opts{})
			e.card("tok_visa_1")
			a := e.auth("tok_visa_1", 4000, "")
			e.rule(`{"mode":"reversal_races_capture","auth_id":"` + a.ID + `","order":"` + tc.order + `"}`)
			v := e.amount(a.ID, "captures", 1000, 201)
			equalStrings(t, "issuer MTIs", e.issuer.mtis(), tc.want...)
			eq(t, "raced", v.Raced, true)
			eq(t, "reversed", v.Reversed, int64(4000))
			eq(t, "captured", v.Captured, int64(1000))
			eq(t, "fault counted", e.stats().Counters.Applied[cardnet.ModeReversalRacesCapture], 1)
		})
	}
	t.Run("seeded order repeats", func(t *testing.T) {
		order := func() string {
			e := newEnv(t, opts{seed: 7})
			e.card("tok_visa_1")
			a := e.auth("tok_visa_1", 4000, "")
			e.rule(`{"mode":"reversal_races_capture"}`)
			e.amount(a.ID, "captures", 1000, 201)
			return strings.Join(e.issuer.mtis(), ",")
		}
		eq(t, "same seed, same order", order(), order())
	})
	t.Run("bad order", func(t *testing.T) {
		e := newEnv(t, opts{})
		e.must("POST", "/faults", `{"mode":"duplicate_auth","order":"capture_first"}`, 400)
	})
}

func TestChargebackAfterRefund(t *testing.T) {
	e := newEnv(t, opts{})
	e.card("tok_visa_1")
	a := e.auth("tok_visa_1", 10000, "")
	e.amount(a.ID, "captures", 10000, 201)
	e.amount(a.ID, "refunds", 10000, 201)
	e.op(a.ID, "chargebacks", `{"amount_minor":1000,"reason":"not_received"}`, 409)
	eq(t, "no notice", len(e.issuer.notices), 0)

	e.rule(`{"mode":"chargeback_after_refund","auth_id":"` + a.ID + `","count":1}`)
	v := e.op(a.ID, "chargebacks", `{"amount_minor":10000,"reason":"not_received"}`, 201)
	eq(t, "refunded", v.Refunded, int64(10000))
	eq(t, "charged back", v.ChargedBack, int64(10000))
	eq(t, "notices", len(e.issuer.notices), 1)
	eq(t, "fault counted", e.stats().Counters.Applied[cardnet.ModeChargebackAfterRefund], 1)
	e.op(a.ID, "chargebacks", `{"amount_minor":1,"reason":"fraud"}`, 409)
}

func TestFaultRuleAPI(t *testing.T) {
	e := newEnv(t, opts{})
	e.must("POST", "/faults", `{"mode":"nope"}`, 400)
	e.must("POST", "/faults", `{"mode":"issuer_timeout","auth_id":"auth-1"}`, 400)
	e.must("POST", "/faults", `{"mode":"duplicate_auth","count":-1}`, 400)
	e.must("POST", "/faults", `{"mode":"duplicate_auth","extra":1}`, 400)
	e.rule(`{"mode":"duplicate_auth"}`)
	e.rule(`{"mode":"duplicate_capture","token":"x"}`)
	eq(t, "rules", len(e.stats().Rules), 2)
	e.must("DELETE", "/faults?id=1", "", 204)
	e.must("DELETE", "/faults?id=1", "", 404)
	e.must("DELETE", "/faults", "", 204)
	eq(t, "rules", len(e.stats().Rules), 0)
	// rules narrowed to another token do not match
	e.card("tok_visa_1")
	e.rule(`{"mode":"duplicate_auth","token":"someone_else"}`)
	e.auth("tok_visa_1", 100, "")
	eq(t, "0100s", len(e.issuer.ofType(iso8583.MTIAuthRequest)), 1)
}

func TestCardVaultRefusals(t *testing.T) {
	e := newEnv(t, opts{})
	for name, body := range map[string]string{
		"real-looking BIN": `{"token":"tok_1234","pan":"4111111111111111","expiry":"2912"}`,
		"bad luhn":         `{"token":"tok_1234","pan":"4000001234567890","expiry":"2912"}`,
		"letters":          `{"token":"tok_1234","pan":"40000012345678AB","expiry":"2912"}`,
		"bad expiry":       `{"token":"tok_1234","pan":"` + testPAN + `","expiry":"2913"}`,
		"bad token":        `{"token":"x","pan":"` + testPAN + `","expiry":"2912"}`,
		"unknown field":    `{"token":"tok_1234","pan":"` + testPAN + `","expiry":"2912","cvv":"123"}`,
	} {
		code, b := e.call("POST", "/cards", body)
		if code != 400 {
			t.Errorf("%s: %d %s", name, code, b)
		}
		if strings.Contains(string(b), "4111111111111111") || strings.Contains(string(b), testPAN) {
			t.Errorf("%s: response echoes the card number: %s", name, b)
		}
	}
	eq(t, "cards loaded", len(e.net.Cards()), 0)
}

// TestNoPANInOutput runs a journey with every fault path and checks that
// the full card number and expiry are in no log line, API response or
// message record.
func TestNoPANInOutput(t *testing.T) {
	e := newEnv(t, opts{timeout: 150 * time.Millisecond, standIn: 5000, reverse: true})
	var out bytes.Buffer
	note := func(b []byte) { out.Write(b) }
	_, b := e.call("POST", "/cards", `{"token":"tok_visa_1","pan":"`+testPAN+`","expiry":"`+testExpiry+`"}`)
	note(b)
	_, b = e.call("GET", "/cards", "")
	note(b)
	a := e.auth("tok_visa_1", 4000, "")
	e.amount(a.ID, "captures", 1000, 201)
	e.amount(a.ID, "refunds", 500, 201)
	e.op(a.ID, "chargebacks", `{"amount_minor":100,"reason":"fraud"}`, 201)
	e.amount(a.ID, "captures", 99999, 409)
	e.issuer.delay = 500 * time.Millisecond
	e.auth("tok_visa_1", 3000, "") // timeout, stand-in, reversal
	for _, p := range []string{"/authorisations", "/messages", "/faults", "/settings"} {
		_, b := e.call("GET", p, "")
		note(b)
	}
	code, b := e.call("POST", "/cards", `{"token":"tok_x","pan":"`+testPAN+`","expiry":"2912","cvv":"123"}`)
	note(b)
	eq(t, "unknown field", code, 400)
	time.Sleep(600 * time.Millisecond)

	for what, text := range map[string]string{"api output": out.String(), "logs": e.logs.String(), "notice": strings.Join(e.issuer.noticeRaw, "\n")} {
		if strings.Contains(text, testPAN) {
			t.Errorf("%s contains the full card number", what)
		}
		if strings.Contains(text, testExpiry) && what != "api output" {
			t.Errorf("%s contains the card expiry", what)
		}
		if strings.Contains(text, "400000123456") || strings.Contains(text, "345678") && what != "api output" {
			t.Errorf("%s contains part of the card number beyond the mask", what)
		}
	}
	if e.logs.Len() == 0 {
		t.Error("expected some log output")
	}
	if !strings.Contains(e.logs.String(), `"chargeback raised"`) {
		t.Error("expected the chargeback to be logged")
	}
}

func TestMutualTLSRefusals(t *testing.T) {
	t.Run("issuer certificate from another CA", func(t *testing.T) {
		ca := mtlstest.NewCA(t, "mizan-test-ca")
		rogue := mtlstest.NewCA(t, "rogue-ca")
		fi := newIssuer(t, rogue) // presents a rogue-signed "cards" certificate
		e := newEnvWith(t, ca, fi, ca.Issue("simulators"), opts{})
		e.card("tok_visa_1")
		e.must("POST", "/authorisations", `{"token":"tok_visa_1","merchant_id":"M","amount_minor":100}`, 502)
		eq(t, "issuer saw nothing", len(fi.seen()), 0)
		eq(t, "issuer errors", e.stats().Counters.IssuerErrors, 1)
		eq(t, "no authorisation left behind", len(e.net.Authorisations()), 0)
	})
	t.Run("issuer certificate with the wrong name", func(t *testing.T) {
		ca := mtlstest.NewCA(t, "mizan-test-ca")
		fi := newIssuer(t, ca)
		cfg, err := mtls.ServerConfig(ca.Issue("payments")) // right CA, wrong service
		if err != nil {
			t.Fatal(err)
		}
		ln, _ := tls.Listen("tcp", "127.0.0.1:0", cfg)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go fi.serve(c)
			}
		}()
		fi.addr = ln.Addr().String()
		e := newEnvWith(t, ca, fi, ca.Issue("simulators"), opts{})
		e.card("tok_visa_1")
		e.must("POST", "/authorisations", `{"token":"tok_visa_1","merchant_id":"M","amount_minor":100}`, 502)
		eq(t, "issuer saw nothing", len(fi.seen()), 0)
	})
	t.Run("network certificate from another CA", func(t *testing.T) {
		ca := mtlstest.NewCA(t, "mizan-test-ca")
		fi := newIssuer(t, ca)
		// The network trusts the right CA but presents a certificate the
		// issuer's CA did not sign.
		rogue := mtlstest.NewCA(t, "rogue-ca")
		files := rogue.Issue("simulators")
		files.CA = ca.Issue("simulators").CA
		e := newEnvWith(t, ca, fi, files, opts{})
		e.card("tok_visa_1")
		e.must("POST", "/authorisations", `{"token":"tok_visa_1","merchant_id":"M","amount_minor":100}`, 502)
		eq(t, "issuer saw nothing", len(fi.seen()), 0)
		fi.mu.Lock()
		peers := len(fi.peers)
		fi.mu.Unlock()
		eq(t, "no verified peer", peers, 0)
	})
	t.Run("chargeback notice to an untrusted issuer", func(t *testing.T) {
		ca := mtlstest.NewCA(t, "mizan-test-ca")
		fi := newIssuer(t, ca)
		rogue := mtlstest.NewCA(t, "rogue-ca")
		bad := newIssuer(t, rogue)
		// Point a second network at the rogue HTTPS endpoint.
		n, err := cardnet.New(cardnet.Config{IssuerAddr: fi.addr, NotifyURL: bad.url, TLS: ca.Issue("simulators"), Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer n.Close()
		if _, err := n.AddCard("tok_visa_1", testPAN, testExpiry); err != nil {
			t.Fatal(err)
		}
		av, err := n.Authorise(context.Background(), cardnet.AuthoriseRequest{Token: "tok_visa_1", Merchant: cardnet.Merchant{ID: "M"}, Amount: 1000})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := n.Capture(context.Background(), av.ID, 1000); err != nil {
			t.Fatal(err)
		}
		if _, err := n.Chargeback(context.Background(), av.ID, 1000, "fraud"); err == nil {
			t.Fatal("a notice to an issuer outside the CA must fail")
		}
		eq(t, "no notices", len(bad.notices), 0)
		eq(t, "no chargeback recorded", len(n.Authorisations()[0].Chargebacks), 0)
	})
	t.Run("config", func(t *testing.T) {
		ca := mtlstest.NewCA(t, "mizan-test-ca")
		if _, err := cardnet.New(cardnet.Config{TLS: ca.Issue("simulators")}); err == nil {
			t.Error("no issuer address must be refused")
		}
		if _, err := cardnet.New(cardnet.Config{IssuerAddr: "x:1"}); err == nil {
			t.Error("no certificate must be refused")
		}
	})
}

func TestFrames(t *testing.T) {
	var b bytes.Buffer
	if err := cardnet.WriteFrame(&b, []byte("0100abc")); err != nil {
		t.Fatal(err)
	}
	eq(t, "wire", b.String(), "\x00\x070100abc")
	got, err := cardnet.ReadFrame(&b)
	if err != nil || string(got) != "0100abc" {
		t.Fatalf("read = %q, %v", got, err)
	}
	if cardnet.WriteFrame(&b, nil) == nil || cardnet.WriteFrame(&b, make([]byte, iso8583.MaxMessageSize+1)) == nil {
		t.Error("empty and oversize frames must be refused on write")
	}
	for name, in := range map[string]string{
		"empty": "", "zero length": "\x00\x00", "oversize": "\xff\xffabc", "truncated header": "\x00",
		"truncated body": "\x00\x05ab",
	} {
		if _, err := cardnet.ReadFrame(strings.NewReader(in)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestBadResponseFromIssuer(t *testing.T) {
	// An issuer that answers with the wrong STAN is an error, not an approval.
	ca := mtlstest.NewCA(t, "mizan-test-ca")
	fi := newIssuer(t, ca)
	cfg, _ := mtls.ServerConfig(ca.Issue("cards"))
	ln, _ := tls.Listen("tcp", "127.0.0.1:0", cfg)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				raw, err := cardnet.ReadFrame(c)
				if err != nil {
					return
				}
				m, _ := iso8583.Decode(raw)
				r := &iso8583.Message{MTI: "0110", ProcessingCode: m.ProcessingCode, Amount: m.Amount, TransmissionDateTime: m.TransmissionDateTime,
					STAN: "999999", AcquirerID: m.AcquirerID, RRN: m.RRN, TerminalID: m.TerminalID, Currency: m.Currency, ResponseCode: "00", AuthCode: "ABCDEF"}
				out, _ := iso8583.Encode(r)
				_ = cardnet.WriteFrame(c, out)
			}()
		}
	}()
	fi.addr = ln.Addr().String()
	e := newEnvWith(t, ca, fi, ca.Issue("simulators"), opts{})
	e.card("tok_visa_1")
	e.must("POST", "/authorisations", `{"token":"tok_visa_1","merchant_id":"M","amount_minor":100}`, 502)
}
