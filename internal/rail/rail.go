package rail

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// Config configures a Rail.
type Config struct {
	Participants []Participant
	// Seed seeds the fault randomness (probability rolls and jitter).
	Seed int64
	// TLS is the rail's own certificate, presented when it calls
	// participants back. When empty the callbacks are plain HTTP, which is
	// for unit tests only.
	TLS mtls.Files
	// BusinessDate is the day entries are booked on. Zero is today (UTC).
	BusinessDate time.Time
	// Now is the clock; default time.Now.
	Now    func() time.Time
	Logger *slog.Logger
	// Tracing, if enabled, gives each participant request a server span and
	// each callback a client span in the same trace (docs/design/tracing.md).
	// Nil is off.
	Tracing *otel.Provider

	// HangMax bounds how long a timeout fault holds a submission open
	// (default 30s). DeliveryTimeout bounds one callback (default 5s).
	// OutOfOrderGap is the pause before a PDNG that follows a final status
	// (default 20ms).
	HangMax         time.Duration
	DeliveryTimeout time.Duration
	OutOfOrderGap   time.Duration
}

// Txn is the rail's record of one transfer.
type Txn struct {
	UETR      string
	E2E       string
	MsgID     string
	Amount    iso20022.Amount
	DebtorIBN string // debtor account
	CdtrIBN   string // creditor account
	DebtorBIC string
	CdtrBIC   string
	Transfer  iso20022.CreditTransfer

	State     State
	Reason    string    // reason code when rejected
	SettledOn time.Time // business date, when settled

	// Returned is the amount returned by pacs.004 (0 when none).
	Returned     int64
	ReturnReason string

	inFlight    bool
	fingerprint string
}

type entry struct {
	iban  string
	ccy   string
	minor int64 // positive credit, negative debit
	date  time.Time
	e2e   string
	uetr  string
}

// Rail is the simulator. Its methods are safe for concurrent use.
type Rail struct {
	cfg    Config
	log    *slog.Logger
	now    func() time.Time
	byBIC  map[string]*Participant
	byName map[string]*Participant
	// readers maps a read-only certificate name to the participant it reads for.
	readers map[string]*Participant

	clients map[string]*http.Client

	mu       sync.Mutex
	rng      *rand.Rand
	faults   *faults
	txns     map[string]*Txn
	order    []string
	entries  []entry
	accounts map[string]string // IBAN -> owning participant bic8
	acctCcy  map[string]string
	position map[string]map[string]int64 // bic8 -> currency -> net minor
	date     time.Time
	seq      int
	closed   bool
	delivery map[string]int // "pacs.002 ok", "pacs.002 failed", ...

	closing chan struct{}
	wg      sync.WaitGroup
}

// New validates cfg and returns a Rail. Close it when done.
func New(cfg Config) (*Rail, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.HangMax <= 0 {
		cfg.HangMax = 30 * time.Second
	}
	if cfg.DeliveryTimeout <= 0 {
		cfg.DeliveryTimeout = 5 * time.Second
	}
	if cfg.OutOfOrderGap <= 0 {
		cfg.OutOfOrderGap = 20 * time.Millisecond
	}
	r := &Rail{
		cfg: cfg, log: cfg.Logger, now: cfg.Now,
		byBIC: map[string]*Participant{}, byName: map[string]*Participant{},
		clients: map[string]*http.Client{}, readers: map[string]*Participant{},
		rng:    rand.New(rand.NewSource(cfg.Seed)), //nolint:gosec // seeded on purpose: reproducible faults
		faults: newFaults(), txns: map[string]*Txn{},
		accounts: map[string]string{}, acctCcy: map[string]string{},
		position: map[string]map[string]int64{}, delivery: map[string]int{},
		closing: make(chan struct{}),
	}
	if len(cfg.Participants) == 0 {
		return nil, errors.New("rail: no participants")
	}
	secure := cfg.TLS != (mtls.Files{})
	for i := range cfg.Participants {
		p := cfg.Participants[i]
		if err := p.validate(secure); err != nil {
			return nil, fmt.Errorf("rail: %w", err)
		}
		if r.byBIC[bic8(p.BIC)] != nil || r.byName[p.Name] != nil {
			return nil, fmt.Errorf("rail: participant %s duplicates another BIC or name", p.BIC)
		}
		r.byBIC[bic8(p.BIC)], r.byName[p.Name] = &p, &p
		for _, n := range p.StatementReaders {
			if r.readers[n] != nil {
				return nil, fmt.Errorf("rail: statement reader %q listed twice", n)
			}
			r.readers[n] = &p
		}
		c := &http.Client{Timeout: cfg.DeliveryTimeout}
		if secure {
			tc, err := mtls.ClientConfig(cfg.TLS, p.Name)
			if err != nil {
				return nil, err
			}
			c.Transport = &http.Transport{TLSClientConfig: tc.Clone()}
		}
		if cfg.Tracing.Enabled() {
			c.Transport = cfg.Tracing.HTTPTransport(c.Transport)
		}
		r.clients[bic8(p.BIC)] = c
	}
	// A reader name is an identity of its own: it must not also be a
	// participant (which could send) or the reader of two banks.
	for n := range r.readers {
		if r.byName[n] != nil {
			return nil, fmt.Errorf("rail: statement reader %q is also a participant", n)
		}
	}
	d := cfg.BusinessDate
	if d.IsZero() {
		d = cfg.Now()
	}
	r.date = d.UTC().Truncate(24 * time.Hour)
	return r, nil
}

// Close stops accepting work and waits for in-flight processing and
// deliveries. Pending delays are cut short.
func (r *Rail) Close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.closing)
	}
	r.mu.Unlock()
	r.wg.Wait()
	for _, c := range r.clients {
		c.CloseIdleConnections()
	}
}

// sleep waits d, or until the rail closes. It reports whether it waited out.
func (r *Rail) sleep(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.closing:
		return false
	}
}

// spawnLocked runs f in a tracked goroutine. r.mu must be held.
func (r *Rail) spawnLocked(f func()) {
	if r.closed {
		return
	}
	r.wg.Add(1)
	go func() { defer r.wg.Done(); f() }()
}

func (r *Rail) spawn(f func()) {
	r.mu.Lock()
	r.spawnLocked(f)
	r.mu.Unlock()
}

func (r *Rail) nextID(prefix string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	return fmt.Sprintf("%s%010d", prefix, r.seq)
}

func (r *Rail) stamp() time.Time { return r.now().UTC().Truncate(time.Second) }

// BusinessDate is the day entries are booked on.
func (r *Rail) BusinessDate() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.date
}

var errBackwards = errors.New("business date cannot go backwards")

// SetBusinessDate moves the business date forward (or leaves it). It cannot
// go back: entries already booked would then sit in the future.
func (r *Rail) SetBusinessDate(d time.Time) error {
	d = d.UTC().Truncate(24 * time.Hour)
	r.mu.Lock()
	defer r.mu.Unlock()
	if d.Before(r.date) {
		return errBackwards
	}
	r.date = d
	return nil
}

// AddRule installs a fault rule and returns it with its id.
func (r *Rail) AddRule(rule Rule) (Rule, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.faults.add(rule)
}

// RemoveRule removes a rule; it reports whether it existed.
func (r *Rail) RemoveRule(id int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.faults.remove(id)
}

// ClearRules removes every rule. Counters are kept.
func (r *Rail) ClearRules() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.faults.clear()
}

// Rules lists the installed rules.
func (r *Rail) Rules() []Rule {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.faults.list()
}

// Counters reports the faults that have landed.
func (r *Rail) Counters() Counters {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.faults.counters()
}

// Deliveries counts callbacks by message and outcome, e.g. "pacs.002 ok".
func (r *Rail) Deliveries() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]int, len(r.delivery))
	for k, v := range r.delivery {
		out[k] = v
	}
	return out
}

// Transfer returns a copy of the rail's record of a UETR.
func (r *Rail) Transfer(uetr string) (Txn, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.txns[uetr]
	if !ok {
		return Txn{}, false
	}
	return *t, true
}

// Transfers lists every record in arrival order.
func (r *Rail) Transfers() []Txn {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Txn, 0, len(r.order))
	for _, u := range r.order {
		out = append(out, *r.txns[u])
	}
	return out
}

// Position is a participant's net settled position per currency.
func (r *Rail) Position() map[string]map[string]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]map[string]int64{}
	for b, m := range r.position {
		out[b] = map[string]int64{}
		for c, v := range m {
			out[b][c] = v
		}
	}
	return out
}

type result struct {
	code int
	msg  string
	hang bool // a timeout fault: hold the response open
}

func ok() result { return result{code: http.StatusAccepted, msg: "accepted"} }

func fingerprint(ct iso20022.CreditTransfer) string {
	return fmt.Sprintf("%s|%d|%s|%s|%s|%s|%s", ct.EndToEndID, ct.Amount.Minor, ct.Amount.Currency,
		ct.Debtor.IBAN, ct.Creditor.IBAN, bic8(ct.Debtor.AgentBIC), bic8(ct.Creditor.AgentBIC))
}

// submit takes a credit transfer from participant p. The transfer is processed
// after the answer, so ctx's cancellation is dropped, but its trace is kept:
// the callbacks a submission leads to, however late, are children of that
// submission's span (docs/design/tracing.md).
func (r *Rail) submit(ctx context.Context, p *Participant, ct iso20022.CreditTransfer, extra []Rule) result {
	if bic8(ct.Debtor.AgentBIC) != bic8(p.BIC) {
		return result{code: http.StatusForbidden, msg: "debtor agent is not the caller"}
	}
	ctx = context.WithoutCancel(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return result{code: http.StatusServiceUnavailable, msg: "shutting down"}
	}
	t := r.txns[ct.UETR]
	switch {
	case t == nil:
		t = &Txn{
			UETR: ct.UETR, E2E: ct.EndToEndID, MsgID: ct.MessageID, Amount: ct.Amount,
			DebtorIBN: ct.Debtor.IBAN, CdtrIBN: ct.Creditor.IBAN,
			DebtorBIC: ct.Debtor.AgentBIC, CdtrBIC: ct.Creditor.AgentBIC,
			Transfer: ct, State: StateReceived, fingerprint: fingerprint(ct),
		}
		r.txns[ct.UETR] = t
		r.order = append(r.order, ct.UETR)
	case t.fingerprint != fingerprint(ct):
		return result{code: http.StatusConflict, msg: "UETR already used for a different transfer"}
	case t.inFlight:
		return ok()
	case t.State.Final():
		// Idempotent: same final status again, nothing settles.
		snap := *t
		r.spawnLocked(func() { r.sendStatus(ctx, snap, statusOf(snap), snap.Reason) })
		return ok()
	default: // dropped earlier: the sender is trying again
		if err := transition(t.State, StateReceived); err != nil {
			return result{code: http.StatusInternalServerError, msg: "state error"}
		}
		t.State = StateReceived
	}
	pl := r.faults.decide(r.rng, bic8(p.BIC), t.UETR, extra)
	t.inFlight = true
	r.spawnLocked(func() { r.process(ctx, t, p, pl) })
	return result{code: http.StatusAccepted, msg: "accepted", hang: pl.timeout}
}

func statusOf(t Txn) iso20022.TxStatus {
	if t.State == StateSettled {
		return iso20022.StatusACSC
	}
	return iso20022.StatusRJCT
}

// process runs one transfer through the rail.
func (r *Rail) process(ctx context.Context, t *Txn, sender *Participant, pl plan) {
	if !r.sleep(pl.delay) || pl.drop || pl.timeoutHold {
		r.mu.Lock()
		t.State, t.inFlight = StateDropped, false
		r.mu.Unlock()
		return
	}

	r.mu.Lock()
	reason := r.reject(t, sender)
	if reason == "" && pl.failCode != "" {
		reason = pl.failCode
	}
	if reason != "" {
		t.State, t.Reason = StateRejected, reason
	} else {
		r.settle(t, sender)
	}
	t.inFlight = false
	snap := *t
	creditor := r.byBIC[bic8(t.CdtrBIC)]
	r.mu.Unlock()

	if snap.State == StateSettled && creditor != nil {
		r.spawn(func() { r.sendInbound(ctx, creditor, snap) })
	}
	if pl.timeout {
		return // the caller never hears; the outcome is only on the statement
	}
	if pl.late && !r.sleep(pl.lateDelay) {
		return
	}
	r.sendStatus(ctx, snap, statusOf(snap), snap.Reason)
	if pl.duplicate {
		r.sendStatus(ctx, snap, statusOf(snap), snap.Reason)
	}
	if pl.outOfOrder && r.sleep(r.cfg.OutOfOrderGap) {
		r.sendStatus(ctx, snap, iso20022.StatusPDNG, "")
	}
}

// reject returns the reason a transfer cannot settle, or "". Caller holds mu.
func (r *Rail) reject(t *Txn, sender *Participant) string {
	creditor := r.byBIC[bic8(t.CdtrBIC)]
	switch {
	case creditor == nil:
		return ReasonUnknownBank
	case creditor.Reject[t.CdtrIBN] != "":
		return creditor.Reject[t.CdtrIBN]
	case sender.MaxAmount > 0 && t.Amount.Minor > sender.MaxAmount:
		return ReasonAmountLimit
	case sender.DebitCap > 0 && r.position[bic8(sender.BIC)][t.Amount.Currency]-t.Amount.Minor < -sender.DebitCap:
		return ReasonInsufficient
	}
	return ""
}

// settle books a transfer: final and instant. Caller holds mu.
func (r *Rail) settle(t *Txn, sender *Participant) {
	t.State, t.SettledOn = StateSettled, r.date
	r.book(t.DebtorIBN, bic8(sender.BIC), t.Amount.Currency, -t.Amount.Minor, t)
	r.book(t.CdtrIBN, bic8(t.CdtrBIC), t.Amount.Currency, t.Amount.Minor, t)
}

func (r *Rail) book(iban, owner, ccy string, minor int64, t *Txn) {
	r.accounts[iban], r.acctCcy[iban] = owner, ccy
	r.entries = append(r.entries, entry{iban: iban, ccy: ccy, minor: minor, date: r.date, e2e: t.E2E, uetr: t.UETR})
	if r.position[owner] == nil {
		r.position[owner] = map[string]int64{}
	}
	r.position[owner][ccy] += minor
}

// returnPayment books a pacs.004. Caller is the creditor's bank.
func (r *Rail) returnPayment(ctx context.Context, p *Participant, pr iso20022.PaymentReturn) result {
	ctx = context.WithoutCancel(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.txns[pr.OriginalUETR]
	switch {
	case t == nil:
		return result{code: http.StatusNotFound, msg: "unknown UETR"}
	case bic8(t.CdtrBIC) != bic8(p.BIC):
		return result{code: http.StatusForbidden, msg: "only the creditor's bank can return"}
	case t.State != StateSettled || t.E2E != pr.OriginalEndToEndID:
		return result{code: http.StatusConflict, msg: "no settled transfer with these references"}
	case pr.Amount.Currency != t.Amount.Currency || pr.Amount.Minor > t.Amount.Minor:
		return result{code: http.StatusUnprocessableEntity, msg: "returned amount exceeds the transfer"}
	case t.Returned != 0:
		if t.Returned == pr.Amount.Minor {
			return ok() // same return again: posted once
		}
		return result{code: http.StatusConflict, msg: "transfer already returned"}
	}
	debtorBank := r.byBIC[bic8(t.DebtorBIC)]
	t.Returned, t.ReturnReason = pr.Amount.Minor, pr.ReasonCode
	r.book(t.CdtrIBN, bic8(t.CdtrBIC), t.Amount.Currency, -pr.Amount.Minor, t)
	r.book(t.DebtorIBN, bic8(t.DebtorBIC), t.Amount.Currency, pr.Amount.Minor, t)
	if debtorBank != nil {
		r.spawnLocked(func() {
			body, err := iso20022.BuildPaymentReturn(pr)
			if err != nil {
				r.log.Error("rebuild pacs.004", "error", err)
				return
			}
			r.deliver(ctx, debtorBank, "pacs.004", body)
		})
	}
	return ok()
}

// statement builds the camt.053 of an account for a business date from the
// rail's own record: opening is everything booked before the date.
func (r *Rail) statement(p *Participant, ibanStr string, date time.Time) (iso20022.Statement, result) {
	r.mu.Lock()
	owner, known := r.accounts[ibanStr]
	ccy := r.acctCcy[ibanStr]
	if !known {
		r.mu.Unlock()
		return iso20022.Statement{}, result{code: http.StatusNotFound, msg: "no settled activity for this account"}
	}
	if owner != bic8(p.BIC) {
		r.mu.Unlock()
		return iso20022.Statement{}, result{code: http.StatusForbidden, msg: "not your account"}
	}
	var opening int64
	var today []iso20022.Entry
	for _, e := range r.entries {
		if e.iban != ibanStr {
			continue
		}
		switch {
		case e.date.Before(date):
			opening += e.minor
		case e.date.Equal(date):
			ind, amt := iso20022.Credit, e.minor
			if amt < 0 {
				ind, amt = iso20022.Debit, -amt
			}
			today = append(today, iso20022.Entry{
				Amount: iso20022.Amount{Minor: amt, Currency: ccy}, Indicator: ind,
				BookingDate: e.date, ValueDate: e.date, EndToEndID: e.e2e, UETR: e.uetr,
			})
		}
	}
	r.mu.Unlock()

	return r.assemble(iso20022.Statement{
		StatementID: fmt.Sprintf("STMT%s%s", date.Format("20060102"), ibanStr[len(ibanStr)-8:]),
		AccountIBAN: ibanStr, Currency: ccy, Entries: today,
	}, opening, date), ok()
}

// participantStatement builds the participant-wide camt.053 for a business
// date: every entry booked on every account the participant owns, whichever
// IBAN it is on (outbound debits, inbound credits, returns both ways). A
// statement has one currency: with activity in several the caller names one
// (400 otherwise). Opening is everything booked before the date.
func (r *Rail) participantStatement(p *Participant, ccy string, date time.Time) (iso20022.Statement, result) {
	owner := bic8(p.BIC)
	r.mu.Lock()
	ccys := map[string]bool{}
	for _, e := range r.entries {
		if r.accounts[e.iban] == owner {
			ccys[e.ccy] = true
		}
	}
	switch {
	case len(ccys) == 0 || (ccy != "" && !ccys[ccy]):
		r.mu.Unlock()
		return iso20022.Statement{}, result{code: http.StatusNotFound, msg: "no settled activity"}
	case ccy == "" && len(ccys) > 1:
		r.mu.Unlock()
		return iso20022.Statement{}, result{code: http.StatusBadRequest, msg: "activity in several currencies: name one with currency="}
	case ccy == "":
		for c := range ccys {
			ccy = c
		}
	}
	var opening int64
	var today []iso20022.Entry
	for _, e := range r.entries {
		if r.accounts[e.iban] != owner || e.ccy != ccy {
			continue
		}
		switch {
		case e.date.Before(date):
			opening += e.minor
		case e.date.Equal(date):
			ind, amt := iso20022.Credit, e.minor
			if amt < 0 {
				ind, amt = iso20022.Debit, -amt
			}
			today = append(today, iso20022.Entry{
				Amount: iso20022.Amount{Minor: amt, Currency: ccy}, Indicator: ind,
				BookingDate: e.date, ValueDate: e.date, EndToEndID: e.e2e, UETR: e.uetr,
			})
		}
	}
	r.mu.Unlock()
	return r.assemble(iso20022.Statement{
		StatementID:  fmt.Sprintf("STMT%s%s", date.Format("20060102"), owner),
		AccountOther: p.BIC, Currency: ccy, Entries: today,
	}, opening, date), ok()
}

// assemble adds the message ids and the opening and closing balances to a
// statement whose entries are set.
func (r *Rail) assemble(st iso20022.Statement, opening int64, date time.Time) iso20022.Statement {
	closing := opening
	for _, e := range st.Entries {
		if e.Indicator == iso20022.Credit {
			closing += e.Amount.Minor
		} else {
			closing -= e.Amount.Minor
		}
	}
	bal := func(typ iso20022.BalanceType, v int64) iso20022.Balance {
		ind := iso20022.Credit
		if v < 0 {
			ind, v = iso20022.Debit, -v
		}
		return iso20022.Balance{Type: typ, Amount: iso20022.Amount{Minor: v, Currency: st.Currency}, Indicator: ind, Date: date}
	}
	st.MessageID, st.CreatedAt = r.nextID("CAMT"), r.stamp()
	st.Balances = []iso20022.Balance{bal(iso20022.BalanceOpening, opening), bal(iso20022.BalanceClosing, closing)}
	return st
}

// sendStatus delivers a pacs.002 for t to the sending bank.
func (r *Rail) sendStatus(ctx context.Context, t Txn, status iso20022.TxStatus, reason string) {
	to := r.byBIC[bic8(t.DebtorBIC)]
	if to == nil {
		return
	}
	body, err := iso20022.BuildStatusReport(iso20022.StatusReport{
		MessageID: r.nextID("RAIL"), CreatedAt: r.stamp(),
		OriginalMessageID: t.MsgID, OriginalMessageName: "pacs.008.001.08",
		OriginalEndToEndID: t.E2E, OriginalUETR: t.UETR, Status: status, ReasonCode: reason,
	})
	if err != nil {
		r.log.Error("build pacs.002", "error", err)
		return
	}
	r.deliver(ctx, to, "pacs.002", body)
}

// sendInbound delivers the pacs.008 of a settled transfer to the receiving bank.
func (r *Rail) sendInbound(ctx context.Context, to *Participant, t Txn) {
	ct := t.Transfer
	ct.CreatedAt = r.stamp()
	ct.MessageID = r.nextID("RAIL")
	body, err := iso20022.BuildCreditTransfer(ct)
	if err != nil {
		r.log.Error("build inbound pacs.008", "error", err)
		return
	}
	r.deliver(ctx, to, "pacs.008", body)
}

// deliver POSTs one message to a participant's callback, once. A failure is
// logged and counted; the rail does not retry. ctx carries the trace of the
// request that led to it, sent as HTTP headers only, never in the message.
func (r *Rail) deliver(ctx context.Context, to *Participant, kind string, body []byte) {
	if to.CallbackURL == "" {
		return
	}
	outcome := "ok"
	defer func() {
		r.mu.Lock()
		r.delivery[kind+" "+outcome]++
		r.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, r.cfg.DeliveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to.CallbackURL, bytes.NewReader(body))
	if err != nil {
		outcome = "failed"
		return
	}
	req.Header.Set("Content-Type", "application/xml")
	req.Header.Set("X-Rail-Message", kind)
	resp, err := r.clients[bic8(to.BIC)].Do(req)
	if err != nil {
		outcome = "failed"
		r.log.WarnContext(ctx, "callback failed", "message", kind, "participant", to.BIC, "error", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 300 {
		outcome = "failed"
		r.log.WarnContext(ctx, "callback refused", "message", kind, "participant", to.BIC, "status", resp.StatusCode)
	}
}

// participantByName finds the participant a certificate name stands for, and
// whether the name is a statement reader (read-only) rather than the
// participant itself.
func (r *Rail) participantByName(name string) (p *Participant, readOnly bool) {
	if p = r.byName[name]; p != nil {
		return p, false
	}
	return r.readers[name], true
}

// tlsPeer is the verified peer name of a request.
func tlsPeer(state *tls.ConnectionState) (string, error) {
	if state == nil {
		return "", mtls.ErrNoVerifiedPeer
	}
	return mtls.PeerName(*state)
}

// sortedKeys is for stable output.
func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
