package prove

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cardnet"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// The phase 7 gate scenarios (plan task P7.5).
//
// The card journey (authorisation, partial captures, reversal, refund,
// chargeback, through cardnet into the cards service and on to the ledger)
// needs the cards service's processing (internal/cards/processing,
// cmd/cards), which is not on develop: it reports NOT BUILT. What is on
// develop runs: the token vault (internal/cards/tokens), the card network
// simulator (internal/cardnet), and the scan that no card number is stored
// or logged anywhere the harness can see. See docs/design/pci-scope.md.

// cardJourneyNotBuilt is why the card journey cannot run yet.
const cardJourneyNotBuilt = "card processing (internal/cards/processing, cmd/cards, migrations/cards; P7.4, PR #132) is not on develop: " +
	"there is no issuer for cardnet to talk to, so the journey cardnet -> cards -> ledger (authorisation as a ledger hold, partial " +
	"captures, reversal, refund, chargeback; customer never credited twice) and the issuer's answers to cardnet's faults " +
	"(duplicate 0100 answered identically, capture after expiry refused, reversal racing capture settled once) cannot run"

// stubIssuer stands in for an issuer at cardnet's edge, for the duplicate
// 0100 detector only: it never touches the ledger. dedupe false answers a
// repeated 0100 afresh, the fault the control plants.
type stubIssuer struct {
	addr   string
	dedupe bool

	mu       sync.Mutex
	answered map[string]*iso8583.Message
	seq      int
}

func startStubIssuer(ctx context.Context, e *Embedded, dedupe bool) (*stubIssuer, error) {
	f, ok := e.certs["cards"]
	if !ok {
		return nil, errors.New("no certificate for cards")
	}
	cfg, err := mtls.ServerConfig(f)
	if err != nil {
		return nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	tl := tls.NewListener(ln, cfg)
	si := &stubIssuer{addr: ln.Addr().String(), dedupe: dedupe, answered: map[string]*iso8583.Message{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := tl.Accept()
			if err != nil {
				return
			}
			go si.serve(c)
		}
	}()
	e.closers = append(e.closers, func() { _ = tl.Close(); <-done })
	return si, nil
}

func (si *stubIssuer) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	tc, ok := c.(*tls.Conn)
	if !ok {
		return
	}
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	if tc.HandshakeContext(context.Background()) != nil {
		return
	}
	if peer, err := mtls.PeerName(tc.ConnectionState()); err != nil || peer != "simulators" {
		return
	}
	raw, err := cardnet.ReadFrame(c)
	if err != nil {
		return
	}
	m, err := iso8583.Decode(raw)
	if err != nil || m.MTI != iso8583.MTIAuthRequest {
		return // advices need no answer
	}
	si.mu.Lock()
	key := m.STAN + m.RRN + m.TransmissionDateTime
	r, seen := si.answered[key]
	if !seen || !si.dedupe {
		si.seq++
		r = &iso8583.Message{
			MTI: iso8583.MTIAuthResponse, ProcessingCode: m.ProcessingCode, Amount: m.Amount, TransmissionDateTime: m.TransmissionDateTime,
			STAN: m.STAN, AcquirerID: m.AcquirerID, RRN: m.RRN, TerminalID: m.TerminalID, Currency: m.Currency,
			ResponseCode: iso8583.RespApproved, AuthCode: fmt.Sprintf("S%05d", si.seq%100000),
		}
		si.answered[key] = r
	}
	si.mu.Unlock()
	out, err := iso8583.Encode(r)
	if err != nil {
		return
	}
	_ = cardnet.WriteFrame(c, out)
}

// newCardnet starts the card network simulator in front of an issuer.
func newCardnet(e *Embedded, issuerAddr string, log *slog.Logger) (*cardnet.Network, error) {
	n, err := cardnet.New(cardnet.Config{IssuerAddr: issuerAddr, IssuerName: "cards", NotifyURL: "https://" + issuerAddr,
		TLS: e.certs["simulators"], Seed: 7, Logger: log})
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, n.Close)
	return n, nil
}

// testPAN is a random Luhn-valid 16-digit number in the test range.
func testPAN() (string, error) {
	var b strings.Builder
	b.WriteString(tokens.DefaultBIN)
	for b.Len() < 15 {
		d, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", err
		}
		b.WriteByte("0123456789"[d.Int64()])
	}
	body := b.String()
	for c := byte('0'); c <= '9'; c++ {
		if luhnValid(body + string(c)) {
			return body + string(c), nil
		}
	}
	return "", errors.New("no check digit") // unreachable
}

func luhnValid(s string) bool {
	if len(s) < 2 {
		return false
	}
	sum, dbl := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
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

var digitRun = regexp.MustCompile(`[0-9]+`)

// panHits reports what in text looks like a card number: any of the run's
// known numbers, in decimal or as hex-encoded bytes, anywhere; and any run
// of 13 to 19 digits that is Luhn-valid and starts with the test range's
// prefix. It returns masked descriptions, never the number.
func panHits(text string, known []string) []string {
	var hits []string
	lower := strings.ToLower(text)
	for _, p := range known {
		switch {
		case strings.Contains(text, p):
			hits = append(hits, "known number "+maskPAN(p))
		case strings.Contains(lower, hex.EncodeToString([]byte(p))):
			hits = append(hits, "known number as hex bytes "+maskPAN(p))
		}
	}
	for _, run := range digitRun.FindAllString(text, -1) {
		if len(run) >= 13 && len(run) <= 19 && strings.HasPrefix(run, tokens.DefaultBIN) && luhnValid(run) {
			hits = append(hits, "card-like number "+maskPAN(run))
		}
	}
	return hits
}

func maskPAN(p string) string {
	if len(p) < 10 {
		return strings.Repeat("*", len(p))
	}
	return p[:6] + strings.Repeat("*", len(p)-10) + p[len(p)-4:]
}

// scanDatabases looks for card numbers in every row of every table of
// every database in the cluster, as the superuser. Candidate rows are
// those whose text form holds the test prefix, in decimal or as hex
// bytes; panHits decides.
func scanDatabases(ctx context.Context, e *Embedded, known []string) (tables int, rows int64, hits []string, err error) {
	super, err := e.superPool(ctx, "postgres")
	if err != nil {
		return 0, 0, nil, err
	}
	dbRows, err := super.Query(ctx, `SELECT datname FROM pg_database WHERE NOT datistemplate AND datallowconn ORDER BY 1`)
	if err != nil {
		return 0, 0, nil, err
	}
	dbs, err := pgx.CollectRows(dbRows, pgx.RowTo[string])
	if err != nil {
		return 0, 0, nil, err
	}
	prefixHex := hex.EncodeToString([]byte(tokens.DefaultBIN))
	for _, dbname := range dbs {
		p := super
		if dbname != "postgres" {
			if p, err = e.superPool(ctx, dbname); err != nil {
				return tables, rows, hits, err
			}
		}
		tr, err := p.Query(ctx, `SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind = 'r' AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'
			ORDER BY 1`)
		if err != nil {
			return tables, rows, hits, err
		}
		names, err := pgx.CollectRows(tr, pgx.RowTo[string])
		if err != nil {
			return tables, rows, hits, err
		}
		for _, t := range names {
			tables++
			var n int64
			if err := p.QueryRow(ctx, `SELECT count(*) FROM `+t).Scan(&n); err != nil {
				return tables, rows, hits, fmt.Errorf("count %s.%s: %w", dbname, t, err)
			}
			rows += n
			cr, err := p.Query(ctx, `SELECT x::text FROM `+t+` x WHERE x::text ~ $1 OR lower(x::text) LIKE $2 LIMIT 1000`,
				tokens.DefaultBIN+`[0-9]{7,13}`, "%"+prefixHex+"%")
			if err != nil {
				return tables, rows, hits, fmt.Errorf("scan %s.%s: %w", dbname, t, err)
			}
			cands, err := pgx.CollectRows(cr, pgx.RowTo[string])
			if err != nil {
				return tables, rows, hits, err
			}
			for _, c := range cands {
				for _, h := range panHits(c, known) {
					hits = append(hits, dbname+"."+t+": "+h)
				}
			}
		}
	}
	return tables, rows, hits, nil
}

// lockedBuffer is a log destination the scan can read.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// checkDuplicateAnsweredSame is the duplicate-0100 check: the network
// delivered the identical 0100 twice and the issuer gave the same answer
// both times, by cardnet's own comparison and by the message log.
func checkDuplicateAnsweredSame(s *sc, st cardnet.Stats, msgs []cardnet.MessageRecord) {
	dupSent := st.Counters.Applied[cardnet.ModeDuplicateAuth]
	s.check("cardnet delivered a duplicate 0100", "", dupSent >= 1, "duplicate_auth applied %d times", dupSent)
	s.check("the issuer answered the duplicate 0100 identically (cardnet duplicate_mismatch)", "", st.Counters.DuplicateMismatch == 0,
		"duplicate_mismatch = %d", st.Counters.DuplicateMismatch)
	answers := map[string]map[string]bool{}
	for _, m := range msgs {
		if m.Direction != "from_issuer" || m.MTI != iso8583.MTIAuthResponse {
			continue
		}
		k := m.STAN + "/" + m.RRN
		if answers[k] == nil {
			answers[k] = map[string]bool{}
		}
		answers[k][m.ResponseCode+":"+m.AuthCode] = true
	}
	var differ []string
	for k, a := range answers {
		if len(a) > 1 {
			differ = append(differ, k)
		}
	}
	s.check("every 0110 for one 0100 (same STAN and RRN) carries the same answer", "", len(differ) == 0,
		"%d authorisations answered differently: %v", len(differ), differ)
}

// duplicateAuthRun sends one authorisation through cardnet with the
// duplicate_auth fault on, to the given issuer.
func duplicateAuthRun(ctx context.Context, e *Embedded, dedupe bool) (cardnet.Stats, []cardnet.MessageRecord, error) {
	si, err := startStubIssuer(ctx, e, dedupe)
	if err != nil {
		return cardnet.Stats{}, nil, err
	}
	n, err := newCardnet(e, si.addr, quietLogger(e.log))
	if err != nil {
		return cardnet.Stats{}, nil, err
	}
	pan, err := testPAN()
	if err != nil {
		return cardnet.Stats{}, nil, err
	}
	if _, err := n.AddCard("card-dup", pan, "2912"); err != nil {
		return cardnet.Stats{}, nil, err
	}
	if _, err := n.AddRule(cardnet.Rule{Mode: cardnet.ModeDuplicateAuth, Count: 1}); err != nil {
		return cardnet.Stats{}, nil, err
	}
	if _, err := n.Authorise(ctx, cardnet.AuthoriseRequest{Token: "card-dup", Merchant: cardnet.Merchant{ID: "MERCH0001"}, Amount: 12_500}); err != nil {
		return cardnet.Stats{}, nil, err
	}
	return n.Stats(), n.Messages(), nil
}

func scenarioCardJourney(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	e := sv.emb
	if e == nil {
		return nil, "", errors.New("needs the embedded environment")
	}
	// The detector, calibrated: an issuer that does dedupe passes it. This
	// is a stub at cardnet's edge, not Mizan; it shows the check can pass.
	st, msgs, err := duplicateAuthRun(ctx, e, true)
	if err != nil {
		return nil, "", err
	}
	cal := &sc{}
	checkDuplicateAnsweredSame(cal, st, msgs)
	s.check("detector calibration: a deduplicating stub issuer passes the duplicate-0100 check (not evidence about Mizan)", "",
		!cal.failed(), "%+v", cal.checks)

	// Negative control: an issuer that answers a duplicate 0100 afresh.
	st, msgs, err = duplicateAuthRun(ctx, e, false)
	if err != nil {
		return nil, "", err
	}
	ctl := control("a stub issuer answers the duplicate 0100 with a fresh authorisation code; the duplicate-0100 check must fail",
		func(cs *sc) { checkDuplicateAnsweredSame(cs, st, msgs) })
	return ctl, cardJourneyNotBuilt, nil
}

const vaultSchema = "cardvault"

type vault struct {
	tok    *tokens.Tokenizer
	detok  *tokens.Detokenizer
	tokDB  *pgxpool.Pool
	logBuf *lockedBuffer
}

// startVault puts the token vault in its own schema, with its three roles,
// and an in-memory stand-in for OpenBao transit (cards-pan, cards-index).
func startVault(ctx context.Context, e *Embedded) (*vault, error) {
	super, err := e.superPool(ctx, "postgres")
	if err != nil {
		return nil, err
	}
	for _, g := range []string{"app", "tokenizer", "detokenizer"} {
		if err := execAll(ctx, super, "CREATE ROLE mizan_"+vaultSchema+"_"+g+" NOLOGIN"); err != nil {
			return nil, err
		}
	}
	for _, l := range [][]string{{vaultSchema + "_owner"}, {vaultSchema + "_tok", "mizan_" + vaultSchema + "_tokenizer"},
		{vaultSchema + "_detok", "mizan_" + vaultSchema + "_detokenizer"}} {
		if err := e.login(ctx, super, l[0], l[1:]...); err != nil {
			return nil, err
		}
	}
	if err := execAll(ctx, super, "CREATE SCHEMA "+vaultSchema+" AUTHORIZATION "+vaultSchema+"_owner"); err != nil {
		return nil, err
	}
	owner, err := e.openAs(ctx, vaultSchema+"_owner", "postgres", 2)
	if err != nil {
		return nil, err
	}
	frag, err := tokens.SQL(vaultSchema)
	if err != nil {
		return nil, err
	}
	if err := execAll(ctx, owner, frag); err != nil {
		return nil, err
	}
	v := &vault{logBuf: &lockedBuffer{}}
	if v.tokDB, err = e.openAs(ctx, vaultSchema+"_tok", "postgres", 4); err != nil {
		return nil, err
	}
	detokDB, err := e.openAs(ctx, vaultSchema+"_detok", "postgres", 4)
	if err != nil {
		return nil, err
	}
	keys := customerstest.NewFakeKeys()
	cfg := tokens.Config{Logger: slog.New(slog.NewJSONHandler(v.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	ts, err := tokens.NewPostgres(v.tokDB, vaultSchema)
	if err != nil {
		return nil, err
	}
	ds, err := tokens.NewPostgres(detokDB, vaultSchema)
	if err != nil {
		return nil, err
	}
	if v.tok, err = tokens.NewTokenizer(keys, keys, ts, cfg); err != nil {
		return nil, err
	}
	if v.detok, err = tokens.NewDetokenizer(keys, keys, ds, cfg); err != nil {
		return nil, err
	}
	return v, nil
}

func scenarioNoPAN(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	e := sv.emb
	if e == nil || e.ctr == nil {
		return nil, "", errors.New("needs the embedded Postgres")
	}
	v, err := startVault(ctx, e)
	if err != nil {
		return nil, "", err
	}
	var pans []string
	for range 6 {
		p, err := testPAN()
		if err != nil {
			return nil, "", err
		}
		pans = append(pans, p)
	}

	// The vault: one token per number, never derived from it; the
	// tokenising side cannot read an envelope back; the detokenising side
	// gets the number back.
	var badToken, notStable, notRoundTrip int
	toks := make([]tokens.Token, len(pans))
	for i, p := range pans {
		r, err := v.tok.Tokenize(ctx, iso8583.PAN(p), iso8583.Expiry("2912"))
		if err != nil {
			return nil, "", fmt.Errorf("tokenise: %w", err)
		}
		toks[i] = r.Token
		if !r.Created || !strings.HasPrefix(string(r.Token), "ctk_") || len(panHits(string(r.Token), pans)) > 0 ||
			strings.Contains(string(r.Token), p[len(p)-8:]) {
			badToken++
		}
		again, err := v.tok.Tokenize(ctx, iso8583.PAN(p), iso8583.Expiry("2912"))
		if err != nil || again.Created || again.Token != r.Token {
			notStable++
		}
		c, err := v.detok.Detokenize(ctx, r.Token)
		if err != nil || c.PAN.Reveal() != p {
			notRoundTrip++
		}
	}
	s.check("the vault gives each number a fresh ctk_ token not derived from it", "", badToken == 0, "%d bad tokens", badToken)
	s.check("the same number gets the same token again (blind index), nothing new stored", "", notStable == 0, "%d differ", notStable)
	s.check("the detokenising side gets the number back", "", notRoundTrip == 0, "%d did not round-trip", notRoundTrip)
	var env []byte
	err = v.tokDB.QueryRow(ctx, "SELECT pan_envelope FROM "+vaultSchema+".card_tokens LIMIT 1").Scan(&env)
	s.check("the tokenising role cannot read an envelope (column grants)", "", err != nil && strings.Contains(err.Error(), "42501"),
		"select pan_envelope as the tokenizer: %v", err)

	// The network: the same numbers loaded into cardnet and authorised
	// through a stub issuer, so field 2 crosses the wire.
	si, err := startStubIssuer(ctx, e, true)
	if err != nil {
		return nil, "", err
	}
	netLog := &lockedBuffer{}
	n, err := newCardnet(e, si.addr, slog.New(slog.NewJSONHandler(netLog, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		return nil, "", err
	}
	for i, p := range pans {
		tk := fmt.Sprintf("card-%d", i)
		if _, err := n.AddCard(tk, p, "2912"); err != nil {
			return nil, "", err
		}
		if _, err := n.Authorise(ctx, cardnet.AuthoriseRequest{Token: tk, Merchant: cardnet.Merchant{ID: "MERCH0002"}, Amount: int64(1000 + i)}); err != nil {
			return nil, "", err
		}
	}
	views, err := json.Marshal(struct {
		Messages []cardnet.MessageRecord
		Auths    []cardnet.AuthView
		Cards    []cardnet.CardView
		Stats    cardnet.Stats
	}{n.Messages(), n.Authorisations(), n.Cards(), n.Stats()})
	if err != nil {
		return nil, "", err
	}
	s.check("cardnet sent the numbers to the issuer (field 2 crossed the wire)", "", len(n.Messages()) >= 2*len(pans),
		"%d frames", len(n.Messages()))

	scanLogs := func(cs *sc, logs map[string]string) {
		var hits []string
		for name, text := range logs {
			for _, h := range panHits(text, pans) {
				hits = append(hits, name+": "+h)
			}
		}
		cs.check("no card number in the vault's or cardnet's logs, cardnet's message records or its control API views", "",
			len(hits) == 0, "%d found: %v", len(hits), hits)
	}
	logs := map[string]string{"vault log": v.logBuf.String(), "cardnet log": netLog.String(), "cardnet views": string(views)}
	scanLogs(s, logs)
	tables, rows, hits, err := scanDatabases(ctx, e, pans)
	if err != nil {
		return nil, "", err
	}
	s.check("no card number in any table of any database", "", len(hits) == 0 && tables > 0,
		"%d tables, %d rows scanned; %d found: %v", tables, rows, len(hits), hits)

	// Negative control: the same scans after planting a number in a table
	// and a log line. Both must find it.
	super, err := e.superPool(ctx, "postgres")
	if err != nil {
		return nil, "", err
	}
	if err := execAll(ctx, super, "CREATE SCHEMA panplant", "CREATE TABLE panplant.notes (note text)"); err != nil {
		return nil, "", err
	}
	if _, err := super.Exec(ctx, "INSERT INTO panplant.notes VALUES ($1)", "customer called about card "+pans[0]); err != nil {
		return nil, "", err
	}
	_, _, planted, serr := scanDatabases(ctx, e, pans)
	_, derr := super.Exec(context.WithoutCancel(ctx), "DROP SCHEMA panplant CASCADE")
	if err := errors.Join(serr, derr); err != nil {
		return nil, "", err
	}
	plantedLogs := map[string]string{"planted log": fmt.Sprintf(`{"msg":"authorised","pan":"%s"}`, pans[1])}
	ctl := control("a card number planted in a table (panplant.notes) and in a log line; both scans must find it", func(cs *sc) {
		cs.check("no card number in any table of any database (planted)", "", len(planted) == 0, "%d found: %v", len(planted), planted)
		scanLogs(cs, plantedLogs)
	})
	if ctl.Caught {
		// Both must be caught, not just one.
		failed := 0
		for _, c := range ctl.Checks {
			if !c.OK {
				failed++
			}
		}
		ctl.Caught = failed == len(ctl.Checks)
	}
	return ctl, "", nil
}
