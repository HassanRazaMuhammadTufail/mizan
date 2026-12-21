package prove

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cardnet"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/processing"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// The phase 7 gate scenarios (plan task P7.5).
//
// The card journey runs the cards service's processing engine
// (internal/cards/processing) in process, with its ISO listener and
// chargeback endpoint on mutual TLS, its own database (migrations/cards,
// deploy/postgres/init/08-cards-roles.sql), the token vault in that
// database, and the embedded ledger over gRPC as service "cards". cardnet
// (internal/cardnet) drives it: authorisation, partial captures, reversal,
// refund, chargeback, and the network's faults. The no-PAN scenario scans
// every database, log and simulator record the harness can see. See
// docs/design/pci-scope.md.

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

// cardsEnv is the cards service in process, in front of the embedded
// ledger, with cardnet in front of it.
type cardsEnv struct {
	e        *Embedded
	sv       *Services
	super    *pgxpool.Pool // cards database, superuser: reads only
	ledgerSU *pgxpool.Pool // ledger database, superuser: the hold-expiry step
	eng      *processing.Engine
	net      *cardnet.Network
	logs     *lockedBuffer
	aani     string
	pans     []string
	n        int
}

// cardsDB bootstraps the cards database as every environment does (the
// roles file, then the goose migrations as mizan_cards_migrate) and opens
// it as a login in mizan_cards_app and mizan_cards_tokenizer, like
// mizan_cards_app_login.
func cardsDB(ctx context.Context, e *Embedded) (app, super *pgxpool.Pool, err error) {
	const rolesFile = "08-cards-roles.sql"
	src := filepath.Join(e.repoRoot, "deploy", "postgres", "init", rolesFile)
	if err := e.ctr.CopyFileToContainer(ctx, src, "/tmp/"+rolesFile, 0o644); err != nil {
		return nil, nil, err
	}
	code, rd, err := e.ctr.Exec(ctx, []string{"psql", "-U", "prove", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-q", "-f", "/tmp/" + rolesFile})
	if err != nil {
		return nil, nil, fmt.Errorf("bootstrap %s: %w", rolesFile, err)
	}
	if code != 0 {
		b, _ := io.ReadAll(rd)
		return nil, nil, fmt.Errorf("bootstrap %s: psql exited %d: %s", rolesFile, code, b)
	}
	root, err := e.superPool(ctx, "postgres")
	if err != nil {
		return nil, nil, err
	}
	var stmt string
	if err := root.QueryRow(ctx, `SELECT format('ALTER ROLE mizan_cards_migrate PASSWORD %L', $1::text)`, e.pgPassword).Scan(&stmt); err != nil {
		return nil, nil, err
	}
	if err := execAll(ctx, root, stmt); err != nil {
		return nil, nil, err
	}
	if err := e.login(ctx, root, "prove_cards", "mizan_cards_app", "mizan_cards_tokenizer"); err != nil {
		return nil, nil, err
	}
	mdb, err := sql.Open("pgx", e.dsn("mizan_cards_migrate", "cards"))
	if err != nil {
		return nil, nil, err
	}
	prov, err := goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join(e.repoRoot, "migrations", "cards")))
	if err == nil {
		_, err = prov.Up(ctx)
	}
	_ = mdb.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("migrate cards: %w", err)
	}
	// The engine needs 2*MaxInFlight+2 connections (MaxInFlight 4).
	if app, err = e.openAs(ctx, "prove_cards", "cards", 12); err != nil {
		return nil, nil, err
	}
	if super, err = e.superPool(ctx, "cards"); err != nil {
		return nil, nil, err
	}
	return app, super, nil
}

// startCards starts the cards service's engine, ISO listener and
// chargeback endpoint, and cardnet in front of them.
func startCards(ctx context.Context, e *Embedded, sv *Services) (*cardsEnv, error) {
	app, super, err := cardsDB(ctx, e)
	if err != nil {
		return nil, err
	}
	ce := &cardsEnv{e: e, sv: sv, super: super, logs: &lockedBuffer{}}
	if ce.ledgerSU, err = e.superPool(ctx, "ledger"); err != nil {
		return nil, err
	}
	var settle, suspense string
	for code, dst := range map[string]*string{"settlement:cards:AED": &settle, "suspense:AED": &suspense, "settlement:aani:AED": &ce.aani} {
		if err := sv.LedgerAuditor.QueryRow(ctx, "SELECT id::text FROM ledger.accounts WHERE code = $1", code).Scan(dst); err != nil {
			return nil, fmt.Errorf("ledger account %s: %w", code, err)
		}
	}
	log := slog.New(slog.NewJSONHandler(ce.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	st, err := store.New(app)
	if err != nil {
		return nil, err
	}
	tokStore, err := tokens.NewPostgres(app, "cards")
	if err != nil {
		return nil, err
	}
	keys := customerstest.NewFakeKeys()
	vlt, err := tokens.NewTokenizer(keys, keys, tokStore, tokens.Config{Logger: log})
	if err != nil {
		return nil, err
	}
	lcc, err := e.dialTLS(e.ledgerAddr, "cards")
	if err != nil {
		return nil, err
	}
	ce.eng, err = processing.New(st, vlt, ledgerclient.New(ledgerv1.NewLedgerServiceClient(lcc), ""), processing.Config{
		SettlementAccount: uuid.MustParse(settle), SuspenseAccount: uuid.MustParse(suspense), Logger: log,
	})
	if err != nil {
		return nil, err
	}
	scfg, err := mtls.ServerConfig(e.certs["cards"])
	if err != nil {
		return nil, err
	}
	iln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	lst := processing.NewListener(ce.eng, scfg, 30*time.Second)
	go func() { _ = lst.Serve(iln) }()
	e.closers = append(e.closers, func() { _ = lst.Close() })
	cln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	cb := &http.Server{Handler: ce.eng.ChargebackHandler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = cb.Serve(tls.NewListener(cln, scfg)) }()
	e.closers = append(e.closers, func() { _ = cb.Close() })

	ce.net, err = cardnet.New(cardnet.Config{IssuerAddr: iln.Addr().String(), IssuerName: "cards", NotifyURL: "https://" + cln.Addr().String(),
		TLS: e.certs["simulators"], Seed: 7, Timeout: 30 * time.Second, Logger: log})
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, ce.net.Close)
	return ce, nil
}

// cardholder opens a funded customer account in the ledger, issues a card
// on it in the cards service and loads the card in cardnet's vault. It
// returns cardnet's handle and the ledger account.
func (ce *cardsEnv) cardholder(ctx context.Context, fund int64) (string, uuid.UUID, error) {
	cid := uuid.New()
	c, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	defer cancel()
	a, err := ce.sv.ledgerAdmin.OpenAccount(c, &ledgerv1.OpenAccountRequest{Code: "cust:" + cid.String() + ":AED",
		Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER,
		Currency: currency, CustomerId: cid.String(), BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS})
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("open a cardholder account: %w", err)
	}
	acct := uuid.MustParse(a.GetId())
	if _, err := ce.sv.ledgerMoney.Post(c, &ledgerv1.PostRequest{IdempotencyKey: "p75-fund-" + acct.String(), Code: "payment_in",
		Entries: []*ledgerv1.Entry{
			{AccountId: ce.aani, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: fund, Currency: currency},
			{AccountId: acct.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: fund, Currency: currency},
		}}); err != nil {
		return "", uuid.Nil, fmt.Errorf("fund the cardholder: %w", err)
	}
	pan, err := testPAN()
	if err != nil {
		return "", uuid.Nil, err
	}
	ce.pans = append(ce.pans, pan)
	if _, err := ce.eng.Issue(ctx, iso8583.PAN(pan), "2912", cid, acct); err != nil {
		return "", uuid.Nil, fmt.Errorf("issue a card: %w", err)
	}
	ce.n++
	h := fmt.Sprintf("p75-card-%d", ce.n)
	if _, err := ce.net.AddCard(h, pan, "2912"); err != nil {
		return "", uuid.Nil, err
	}
	return h, acct, nil
}

type cardBal struct{ posted, pending, available int64 }

func (b cardBal) String() string {
	return fmt.Sprintf("posted %d, pending %d, available %d", b.posted, b.pending, b.available)
}

func (ce *cardsEnv) balance(ctx context.Context, acct uuid.UUID) (cardBal, error) {
	c, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	defer cancel()
	a, err := ce.sv.ledgerAdmin.GetAccount(c, &ledgerv1.GetAccountRequest{AccountId: acct.String()})
	if err != nil {
		return cardBal{}, err
	}
	return cardBal{a.GetPostedBalanceMinor(), a.GetPendingBalanceMinor(), a.GetAvailableBalanceMinor()}, nil
}

// cardAuth is the cards service's record of one network authorisation.
type cardAuth struct {
	state                                  string
	captured, reversed, refunded, disputed int64
	holdOpen                               int64
	flags                                  []string
}

func (a cardAuth) has(flag string) bool {
	for _, f := range a.flags {
		if f == flag {
			return true
		}
	}
	return false
}

func (ce *cardsEnv) auth(ctx context.Context, v cardnet.AuthView) (cardAuth, error) {
	var o cardAuth
	err := ce.super.QueryRow(ctx, `SELECT state, captured_minor, reversed_minor, refunded_minor, charged_back_minor, hold_open_minor, flags
		FROM cards.authorisations WHERE stan = $1 AND rrn = $2`, v.STAN, v.RRN).
		Scan(&o.state, &o.captured, &o.reversed, &o.refunded, &o.disputed, &o.holdOpen, &o.flags)
	return o, err
}

// credits lists the ledger credits to a customer account by code.
func (ce *cardsEnv) credits(ctx context.Context, acct uuid.UUID) (map[string][]int64, error) {
	rows, err := ce.sv.LedgerAuditor.Query(ctx, `SELECT t.code, e.amount FROM ledger.entries e JOIN ledger.transactions t ON t.id = e.transaction_id
		WHERE e.account_id = $1 AND e.side = 'credit' AND t.kind = 'posted' ORDER BY e.id`, acct)
	if err != nil {
		return nil, err
	}
	out := map[string][]int64{}
	for rows.Next() {
		var code string
		var amt int64
		if err := rows.Scan(&code, &amt); err != nil {
			rows.Close()
			return nil, err
		}
		out[code] = append(out[code], amt)
	}
	return out, rows.Err()
}

// expireHold makes the ledger expire the card hold on acct, as its
// hold-expiry job would once the clock passes expires_at: inside one
// transaction the test clock is set just past the hold's expiry, the void
// is written exactly as ledger.expire_holds writes it, and the clock is
// put back. No other session ever sees the moved clock, so the ledger
// process's own jobs (day close among them) never act on it.
func (ce *cardsEnv) expireHold(ctx context.Context, acct uuid.UUID) error {
	return pgx.BeginFunc(ctx, ce.ledgerSU, func(tx pgx.Tx) error {
		var hold uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT t.id FROM ledger.transactions t JOIN ledger.entries e ON e.transaction_id = t.id
			WHERE e.account_id = $1 AND t.kind = 'pending' AND t.code = 'card_auth'
			  AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id)`, acct).Scan(&hold); err != nil {
			return fmt.Errorf("find the open card hold: %w", err)
		}
		for _, q := range []string{
			`INSERT INTO ledger.test_clock (at) SELECT expires_at + interval '1 minute' FROM ledger.transactions WHERE id = $1::uuid`,
			`SELECT set_config('mizan.service', 'ledger', true), set_config('mizan.actor', 'system:hold-expiry', true), $1::uuid`,
			`SELECT 1 FROM ledger.accounts WHERE NOT is_hot
			   AND id IN (SELECT account_id FROM ledger.entries WHERE transaction_id = $1::uuid) ORDER BY id FOR UPDATE`,
			`INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, pending_id)
			 SELECT gen_random_uuid(), 'void_pending', 'hold_expiry', 'expire:' || $1::text, sha256(convert_to($1::text, 'UTF8')), $1::text::uuid
			 WHERE ledger.clock_now() >= (SELECT expires_at FROM ledger.transactions WHERE id = $1::text::uuid)`,
		} {
			if _, err := tx.Exec(ctx, q, hold.String()); err != nil {
				return fmt.Errorf("%.60s: %w", strings.TrimSpace(q), err)
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM ledger.test_clock`)
		return err
	})
}

// cardStep checks one cardholder's ledger balances.
type cardStep struct {
	ce   *cardsEnv
	s    *sc
	acct uuid.UUID
}

func (cs cardStep) wantBal(ctx context.Context, what string, want cardBal) {
	got, err := cs.ce.balance(ctx, cs.acct)
	cs.s.check(what, "I3", err == nil && got == want, "ledger balances: %v (err %v), want %v", got, err, want)
}

func scenarioCardJourney(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	e := sv.emb
	if e == nil || e.ctr == nil {
		return nil, "", errors.New("needs the embedded environment")
	}
	ce, err := startCards(ctx, e, sv)
	if err != nil {
		return nil, "", err
	}
	n := ce.net
	fail := func(what string, err error) {
		s.check(what, "", false, "%v", err)
	}

	// 1. The journey: authorise 300, capture 100 then 50, reverse the
	// rest, refund 30, charge back 40.
	h, acct, err := ce.cardholder(ctx, 1000_00)
	if err != nil {
		return nil, "", err
	}
	j := cardStep{ce, s, acct}
	v, err := n.Authorise(ctx, cardnet.AuthoriseRequest{Token: h, Merchant: cardnet.Merchant{ID: "MERCHANT0001"}, Amount: 300_00})
	if err != nil {
		return nil, "", err
	}
	s.check("0100 approved by the cards service with an authorisation code", "", v.State == cardnet.StateApproved && v.ResponseCode == "00" && len(v.AuthCode) == 6,
		"state %s, response %s, code length %d", v.State, v.ResponseCode, len(v.AuthCode))
	j.wantBal(ctx, "authorisation is a ledger hold of 300.00", cardBal{1000_00, 300_00, 700_00})
	if _, err := n.Capture(ctx, v.ID, 100_00); err != nil {
		fail("partial capture 100.00", err)
	}
	j.wantBal(ctx, "partial capture 100.00 settles 100.00 and keeps 200.00 held", cardBal{900_00, 200_00, 700_00})
	if _, err := n.Capture(ctx, v.ID, 50_00); err != nil {
		fail("partial capture 50.00", err)
	}
	j.wantBal(ctx, "second partial capture 50.00 settles 50.00 and keeps 150.00 held", cardBal{850_00, 150_00, 700_00})
	if r, err := n.Reverse(ctx, v.ID, 0); err != nil || r.Reversed != 150_00 {
		s.check("reversal of the rest answered", "", false, "reversed %d, err %v", r.Reversed, err)
	}
	j.wantBal(ctx, "reversal releases the 150.00 still held", cardBal{850_00, 0, 850_00})
	if r, err := n.Refund(ctx, v.ID, 30_00); err != nil || r.Refunded != 30_00 {
		s.check("refund 30.00 approved", "", false, "refunded %d, err %v", r.Refunded, err)
	}
	j.wantBal(ctx, "refund credits 30.00", cardBal{880_00, 0, 880_00})
	if r, err := n.Chargeback(ctx, v.ID, 40_00, "not_as_described"); err != nil || r.ChargedBack != 40_00 {
		s.check("chargeback 40.00 accepted", "", false, "charged back %d, err %v", r.ChargedBack, err)
	}
	j.wantBal(ctx, "chargeback credits 40.00 provisionally", cardBal{920_00, 0, 920_00})
	if o, err := ce.auth(ctx, v); err != nil || o.state != "approved" || o.captured != 150_00 || o.reversed != 150_00 ||
		o.refunded != 30_00 || o.disputed != 40_00 || o.holdOpen != 0 {
		s.check("the cards service's record matches the network's", "", false, "%+v, err %v", o, err)
	} else {
		s.check("the cards service's record matches the network's", "", true, "captured 150.00, reversed 150.00, refunded 30.00, charged back 40.00")
	}
	cr, err := ce.credits(ctx, acct)
	if err != nil {
		return nil, "", err
	}
	s.check("customer credited once for the refund and once for the chargeback", "", len(cr) == 3 && fmt.Sprint(cr["card_refund"]) == "[3000]" &&
		fmt.Sprint(cr["chargeback"]) == "[4000]" && fmt.Sprint(cr["payment_in"]) == "[100000]", "credits by code: %v", cr)

	// 2. duplicate_auth: the same 0100 twice, answered identically, held once.
	h, acct, err = ce.cardholder(ctx, 500_00)
	if err != nil {
		return nil, "", err
	}
	before := n.Stats().Counters
	if _, err := n.AddRule(cardnet.Rule{Mode: cardnet.ModeDuplicateAuth, Token: h, Count: 1}); err != nil {
		return nil, "", err
	}
	v, err = n.Authorise(ctx, cardnet.AuthoriseRequest{Token: h, Merchant: cardnet.Merchant{ID: "MERCHANT0001"}, Amount: 100_00})
	if err != nil {
		return nil, "", err
	}
	after := n.Stats().Counters
	s.check("duplicate 0100: both copies answered (two 0110s)", "", after.Messages["0110 received"] == before.Messages["0110 received"]+2,
		"0110s received %d -> %d", before.Messages["0110 received"], after.Messages["0110 received"])
	checkDuplicateAnsweredSame(s, n.Stats(), n.Messages())
	cardStep{ce, s, acct}.wantBal(ctx, "duplicate 0100 holds once (100.00)", cardBal{500_00, 100_00, 400_00})

	// 3. capture_after_expiry: the ledger hold has expired; the network's
	// late capture is honoured once from the balance, without the hold.
	h, acct, err = ce.cardholder(ctx, 500_00)
	if err != nil {
		return nil, "", err
	}
	v, err = n.Authorise(ctx, cardnet.AuthoriseRequest{Token: h, Merchant: cardnet.Merchant{ID: "MERCHANT0001"}, Amount: 60_00, ValidityDays: 1})
	if err != nil {
		return nil, "", err
	}
	if err := n.SetBusinessDate(n.BusinessDate().AddDate(0, 0, 3)); err != nil {
		return nil, "", err
	}
	if err := ce.expireHold(ctx, acct); err != nil {
		return nil, "", err
	}
	x := cardStep{ce, s, acct}
	x.wantBal(ctx, "expired hold released by the ledger", cardBal{500_00, 0, 500_00})
	if _, err := n.AddRule(cardnet.Rule{Mode: cardnet.ModeCaptureAfterExpiry, Token: h, Count: 1}); err != nil {
		return nil, "", err
	}
	if _, err := n.Capture(ctx, v.ID, 60_00); err != nil {
		fail("capture after expiry sent", err)
	}
	x.wantBal(ctx, "capture after expiry posted once (60.00), no hold", cardBal{440_00, 0, 440_00})
	if o, err := ce.auth(ctx, v); err != nil || o.captured != 60_00 || !o.has("capture_without_hold") {
		s.check("capture after expiry recorded and flagged capture_without_hold", "", false, "%+v, err %v", o, err)
	} else {
		s.check("capture after expiry recorded and flagged capture_without_hold", "", true, "captured 60.00, flags %v", o.flags)
	}

	// 4. reversal_races_capture, both orders: settled once either way.
	for _, order := range []string{cardnet.OrderReversalFirst, cardnet.OrderCaptureFirst} {
		h, acct, err = ce.cardholder(ctx, 500_00)
		if err != nil {
			return nil, "", err
		}
		v, err = n.Authorise(ctx, cardnet.AuthoriseRequest{Token: h, Merchant: cardnet.Merchant{ID: "MERCHANT0001"}, Amount: 100_00})
		if err != nil {
			return nil, "", err
		}
		if _, err := n.AddRule(cardnet.Rule{Mode: cardnet.ModeReversalRacesCapture, Token: h, Count: 1, Order: order}); err != nil {
			return nil, "", err
		}
		if _, err := n.Capture(ctx, v.ID, 40_00); err != nil {
			fail("capture racing a reversal ("+order+")", err)
		}
		cardStep{ce, s, acct}.wantBal(ctx, "reversal racing capture ("+order+"): 40.00 captured once, nothing left held", cardBal{460_00, 0, 460_00})
		o, err := ce.auth(ctx, v)
		ok := err == nil && o.captured == 40_00
		if order == cardnet.OrderReversalFirst {
			ok = ok && o.reversed == 100_00 && o.has("capture_without_hold")
		} else {
			ok = ok && o.reversed == 60_00 && len(o.flags) == 0
		}
		s.check("reversal racing capture ("+order+"): the cards service's record", "", ok, "%+v, err %v", o, err)
	}

	// The network's view of it all.
	c := n.Stats().Counters
	for _, m := range []cardnet.Mode{cardnet.ModeDuplicateAuth, cardnet.ModeCaptureAfterExpiry, cardnet.ModeReversalRacesCapture} {
		s.check("cardnet fault "+string(m)+" applied", "", c.Applied[m] >= 1, "applied %d times", c.Applied[m])
	}
	s.check("cardnet saw no issuer errors and no mismatched duplicate", "", c.IssuerErrors == 0 && c.DuplicateMismatch == 0,
		"issuer_errors %d, duplicate_mismatch %d", c.IssuerErrors, c.DuplicateMismatch)
	hits := panHits(ce.logs.String(), ce.pans)
	s.check("no card number in the cards service's or cardnet's log", "", len(hits) == 0, "%d hits: %v", len(hits), hits)

	// Negative control: a stub issuer that answers the duplicate 0100 afresh.
	st, msgs, err := duplicateAuthRun(ctx, e, false)
	if err != nil {
		return nil, "", err
	}
	ctl := control("a stub issuer answers the duplicate 0100 with a fresh authorisation code; the duplicate-0100 check must fail",
		func(cs *sc) { checkDuplicateAnsweredSame(cs, st, msgs) })
	return ctl, "", nil
}
