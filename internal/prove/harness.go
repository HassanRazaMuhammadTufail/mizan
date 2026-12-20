package prove

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
)

// Faults are the negative controls (ADR-008): each breaks the harness on
// purpose, so a named invariant must fail.
const (
	FaultNone = "none"
	// FaultDoubleCountReplays makes the oracle count every replayed answer
	// as another movement of money. I2 must fail.
	FaultDoubleCountReplays = "double-count-replays"
	// FaultSkipIdempotency sends every retry and every duplicate copy with
	// a fresh idempotency key, as a client without idempotency would. I3
	// must fail.
	FaultSkipIdempotency = "skip-idempotency"
)

// Controls lists every negative control and the invariants it must break.
var Controls = map[string][]string{
	FaultDoubleCountReplays: {"I2"},
	FaultSkipIdempotency:    {"I3"},
}

// Metadata the harness sends. Under mutual TLS the service comes from the
// client certificate and only the actor header is sent.
const (
	serviceHeader = "x-mizan-service"
	actorHeader   = "x-mizan-actor"
	// Actor is who the harness says is acting.
	Actor = "system:prove"
)

const (
	currency      = "AED"
	initialFunds  = 120_000 // fils per customer: low, so transfers reach the limits
	callTimeout   = 10 * time.Second
	maxAttempts   = 40
	longExpiry    = time.Hour
	settleExpiry  = 30 * time.Second
	raceExpiry    = 300 * time.Millisecond
	shortExpiryLo = 800 * time.Millisecond
)

// WorkerControl stops and starts the ledger's background worker, for the
// worker-kill fault. Only the embedded ledger has one.
type WorkerControl interface {
	Start()
	Stop()
	// MidTick counts ticks that were cut off by a Stop.
	MidTick() int64
}

// Target is the ledger under test. Transport is injected: the caller dials.
type Target struct {
	// Admin opens accounts and reads; it is the "prove" identity, which the
	// ledger's policy allows every RPC.
	Admin grpc.ClientConnInterface
	// Money moves money. It must be an identity the database allows the
	// payment transaction codes for (ledger.txn_codes): "payments".
	Money grpc.ClientConnInterface
	// HeaderIdentity sends x-mizan-service (AdminService / MoneyService)
	// for a ledger that takes identities from headers (plaintext test mode).
	// Under mutual TLS it is false and the certificates name the services.
	HeaderIdentity             bool
	AdminService, MoneyService string
	// Auditor is an optional read-only connection as mizan_ledger_auditor.
	Auditor *pgxpool.Pool
	// Worker is optional; without it the worker-kill fault is not run.
	Worker WorkerControl
	// HoldExpiryEvery is the hold-expiry job's interval (the I5 bound).
	HoldExpiryEvery time.Duration
	// Transport describes the connection, for the report.
	Transport string
}

// Config is one run's settings.
type Config struct {
	Name      string
	Seed      uint64
	Workers   int
	Ops       int           // total scenario iterations; 0 means use Duration
	Duration  time.Duration // used when Ops is 0
	Customers int
	Fault     string
	// WorkerKills stops and restarts the ledger worker during the run.
	WorkerKills bool
	// Progress, if set, receives one line per phase.
	Progress func(string)
}

type sendFunc func(ctx context.Context, key string) (*ledgerv1.Transaction, error)

type attemptMode int

const (
	modeNormal  attemptMode = iota
	modeAbort               // cancel the call shortly after it is sent, then retry
	modeTimeout             // a deadline too short to answer, then retry
)

func (m attemptMode) String() string {
	switch m {
	case modeAbort:
		return "client_abort"
	case modeTimeout:
		return "timeout_retry"
	default:
		return "normal"
	}
}

// Counters is a set of named counts, safe for concurrent use.
type Counters struct {
	mu sync.Mutex
	m  map[string]int64
}

// Add adds n to name.
func (c *Counters) Add(name string, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]int64{}
	}
	c.m[name] += n
}

// Max raises name to n if n is larger.
func (c *Counters) Max(name string, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]int64{}
	}
	if n > c.m[name] {
		c.m[name] = n
	}
}

// Snapshot returns a copy.
func (c *Counters) Snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.m))
	for k, v := range c.m {
		out[k] = v
	}
	return out
}

type runner struct {
	cfg    Config
	tgt    Target
	admin  ledgerv1.LedgerServiceClient
	money  ledgerv1.LedgerServiceClient
	oracle *Oracle
	prefix string

	settlement, income string
	customers          []string

	seq       atomic.Int64 // op refs
	fresh     atomic.Int64 // fresh keys under skip-idempotency
	issued    atomic.Int64 // scenario iterations started
	latency   atomic.Int64 // moving average of answered money calls, ns
	scenarios Counters
	faults    Counters
	reasons   Counters
	limits    limitSampler
}

type wstate struct {
	id   int
	rng  *rand.Rand
	sent []sentPost // acknowledged transfers, for I4 probes
}

type sentPost struct {
	ref, key string
	req      *ledgerv1.PostRequest
}

func (r *runner) progress(format string, a ...any) {
	if r.cfg.Progress != nil {
		r.cfg.Progress(fmt.Sprintf("[%s] ", r.cfg.Name) + fmt.Sprintf(format, a...))
	}
}

// ctxAdmin and ctxMoney add the identity metadata.
func (r *runner) ctxAdmin(ctx context.Context) context.Context {
	return r.withIdentity(ctx, r.tgt.AdminService)
}

func (r *runner) ctxMoney(ctx context.Context) context.Context {
	return r.withIdentity(ctx, r.tgt.MoneyService)
}

func (r *runner) withIdentity(ctx context.Context, svc string) context.Context {
	kv := []string{actorHeader, Actor}
	if r.tgt.HeaderIdentity {
		kv = append(kv, serviceHeader, svc)
	}
	return metadata.AppendToOutgoingContext(ctx, kv...)
}

func (r *runner) newRef() string {
	return r.prefix + "-" + strconv.FormatInt(r.seq.Add(1), 10)
}

// Run drives one run against the target and checks the invariants.
func Run(ctx context.Context, tgt Target, cfg Config) (*RunReport, error) {
	if cfg.Workers <= 0 {
		cfg.Workers = 8
	}
	if cfg.Customers < 2 {
		cfg.Customers = 8
	}
	if cfg.Fault == "" {
		cfg.Fault = FaultNone
	}
	if cfg.Fault != FaultNone {
		if _, ok := Controls[cfg.Fault]; !ok {
			return nil, fmt.Errorf("prove: unknown fault %q", cfg.Fault)
		}
	}
	if cfg.Ops <= 0 && cfg.Duration <= 0 {
		return nil, errors.New("prove: set Ops or Duration")
	}
	if tgt.HoldExpiryEvery <= 0 {
		tgt.HoldExpiryEvery = 5 * time.Second
	}
	r := &runner{
		cfg: cfg, tgt: tgt,
		admin:  ledgerv1.NewLedgerServiceClient(tgt.Admin),
		money:  ledgerv1.NewLedgerServiceClient(tgt.Money),
		oracle: NewOracle(),
		// Account codes and refs are unique per run, so runs can share a
		// ledger: lower case, digits and '-' only.
		prefix: fmt.Sprintf("pv%d-%s-%s", cfg.Seed, cfg.Name, strconv.FormatInt(time.Now().UnixNano()%2_000_000_000, 36)),
	}
	r.oracle.DoubleCountReplays = cfg.Fault == FaultDoubleCountReplays
	start := time.Now()

	r.progress("opening %d customer accounts, a settlement account and a hot income account", cfg.Customers)
	if err := r.openAccounts(ctx); err != nil {
		return nil, err
	}
	if err := r.fund(ctx); err != nil {
		return nil, err
	}

	loadCtx, stopLoad := context.WithCancel(ctx)
	var bg sync.WaitGroup
	r.limits = limitSampler{r: r}
	bg.Add(1)
	go func() { defer bg.Done(); r.limits.run(loadCtx) }()
	if cfg.WorkerKills && tgt.Worker != nil {
		bg.Add(1)
		go func() { defer bg.Done(); r.killWorker(loadCtx) }()
	}

	r.progress("running scenarios: workers=%d ops=%d duration=%s fault=%s", cfg.Workers, cfg.Ops, cfg.Duration, cfg.Fault)
	var wg sync.WaitGroup
	for i := range cfg.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := &wstate{id: i, rng: rand.New(rand.NewPCG(cfg.Seed, uint64(i)+1))} //nolint:gosec // seeded load generation, not security
			r.work(ctx, w, start)
		}()
	}
	wg.Wait()
	stopLoad()
	bg.Wait()
	if tgt.Worker != nil {
		tgt.Worker.Start() // a kill may have left it stopped
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	loadDur := time.Since(start)

	rep, err := r.finish(ctx)
	if err != nil {
		return nil, err
	}
	rep.LoadDuration = loadDur.Round(time.Millisecond).String()
	rep.Duration = time.Since(start).Round(time.Millisecond).String()
	return rep, nil
}

func (r *runner) openAccounts(ctx context.Context) error {
	open := func(req *ledgerv1.OpenAccountRequest, limited bool) (string, error) {
		c, cancel := context.WithTimeout(r.ctxAdmin(ctx), callTimeout)
		defer cancel()
		a, err := r.admin.OpenAccount(c, req)
		if err != nil {
			return "", fmt.Errorf("prove: open account %s: %w", req.GetCode(), err)
		}
		r.oracle.AddAccount(AccountModel{
			ID: a.GetId(), Code: req.GetCode(), Type: req.GetType(), Class: req.GetAccountClass(),
			Currency: req.GetCurrency(), Limited: limited, Overdraft: req.GetOverdraftLimitMinor(), Hot: req.GetIsHot(),
		})
		return a.GetId(), nil
	}
	var err error
	if r.settlement, err = open(&ledgerv1.OpenAccountRequest{
		Code: "settlement:" + r.prefix + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: currency,
	}, false); err != nil {
		return err
	}
	if r.income, err = open(&ledgerv1.OpenAccountRequest{
		Code: "income:" + r.prefix + "-fees:AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_REVENUE,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_INCOME, Currency: currency, IsHot: true,
	}, false); err != nil {
		return err
	}
	var seed [32]byte
	binary.LittleEndian.PutUint64(seed[:], r.cfg.Seed)
	ids := rand.NewChaCha8(seed) // customer ids follow the seed
	for i := range r.cfg.Customers {
		cust, err := uuid.NewRandomFromReader(ids)
		if err != nil {
			return err
		}
		var overdraft int64
		if i%4 == 3 {
			overdraft = 50_000
		}
		id, err := open(&ledgerv1.OpenAccountRequest{
			Code: fmt.Sprintf("cust:%s-%d:AED", r.prefix, i), Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, Currency: currency,
			CustomerId: cust.String(), ProductCode: "current",
			BalanceLimit:        ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS,
			OverdraftLimitMinor: overdraft,
		}, true)
		if err != nil {
			return err
		}
		r.customers = append(r.customers, id)
	}
	return nil
}

func (r *runner) fund(ctx context.Context) error {
	for _, c := range r.customers {
		ref := r.newRef()
		legs := []Leg{
			{Account: r.settlement, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, Amount: initialFunds, Currency: currency},
			{Account: c, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, Amount: initialFunds, Currency: currency},
		}
		r.oracle.Begin(Op{Ref: ref, Kind: OpFund, Scenario: "fund", Legs: legs})
		r.do(ctx, ref, ref, 0, modeNormal, r.postSender("payment_in", ref, "prove funding", legs))
		if op, _ := r.oracle.Op(ref); op.State != StateAcked {
			return fmt.Errorf("prove: initial funding refused: %s", op.Reason)
		}
	}
	return nil
}

func toEntries(legs []Leg) []*ledgerv1.Entry {
	out := make([]*ledgerv1.Entry, 0, len(legs))
	for _, l := range legs {
		out = append(out, &ledgerv1.Entry{AccountId: l.Account, Side: l.Side, AmountMinor: l.Amount, Currency: l.Currency})
	}
	return out
}

func (r *runner) postSender(code, ref, desc string, legs []Leg) sendFunc {
	req := &ledgerv1.PostRequest{Code: code, Entries: toEntries(legs), Description: desc, ExternalRef: ref}
	return r.postReqSender(req)
}

func (r *runner) postReqSender(req *ledgerv1.PostRequest) sendFunc {
	return func(ctx context.Context, key string) (*ledgerv1.Transaction, error) {
		q := proto.Clone(req).(*ledgerv1.PostRequest)
		q.IdempotencyKey = key
		return r.money.Post(r.ctxMoney(ctx), q)
	}
}

// retryable says whether an error leaves the outcome unknown, so a client
// must retry with the same key.
func retryable(err error) bool {
	switch status.Code(err) {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable, codes.Aborted, codes.ResourceExhausted:
		return true
	default:
		return false
	}
}

func reasonOf(err error) string {
	if r := ledgererr.Reason(err); r != "" {
		return r
	}
	return status.Code(err).String()
}

// do sends one copy of an operation until it gets a definite answer,
// retrying unknown outcomes with the same key (or, under
// FaultSkipIdempotency, a fresh one). mode is the fault on the first
// attempt.
func (r *runner) do(ctx context.Context, ref, baseKey string, copyIdx int, mode attemptMode, send sendFunc) {
	backoff := 5 * time.Millisecond
	for attempt := range maxAttempts {
		if ctx.Err() != nil {
			break
		}
		key := baseKey
		if r.cfg.Fault == FaultSkipIdempotency && (attempt > 0 || copyIdx > 0) {
			key = fmt.Sprintf("%s-x%d", baseKey, r.fresh.Add(1))
		}
		r.oracle.Sent(ref, key)
		cctx, cancel := context.WithTimeout(ctx, callTimeout)
		if attempt == 0 {
			switch mode {
			case modeAbort:
				// Cancel somewhere between the start of the call and twice
				// the usual answer time: before, during or after the ledger
				// commits.
				time.AfterFunc(r.faultDelay(), cancel)
				r.faults.Add("client_abort.sent", 1)
			case modeTimeout:
				cancel()
				cctx, cancel = context.WithTimeout(ctx, r.faultDelay())
				r.faults.Add("timeout_retry.sent", 1)
			case modeNormal:
			}
		}
		began := time.Now()
		txn, err := send(cctx, key)
		cancel()
		if time.Since(began) > 2*time.Second {
			// A stall, not a fault the harness injected: reported so a
			// liveness problem is visible even when every invariant holds.
			r.faults.Add("calls.slower_than_2s", 1)
		}
		if err == nil && (attempt > 0 || mode == modeNormal) {
			r.observe(time.Since(began))
		}
		if err == nil {
			r.oracle.Acked(ref, key, txn)
			if mode != modeNormal {
				switch {
				case attempt == 0:
					r.faults.Add(mode.String()+".answered_before_fault", 1)
				case txn.GetReplayed():
					// The aborted attempt committed; the client never saw it.
					r.faults.Add(mode.String()+".landed_unseen", 1)
				default:
					r.faults.Add(mode.String()+".not_landed", 1)
				}
			}
			return
		}
		if retryable(err) && ctx.Err() == nil {
			if attempt > 0 || mode == modeNormal {
				r.faults.Add("retries.unknown_outcome", 1)
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, 200*time.Millisecond)
			continue
		}
		reason := reasonOf(err)
		r.reasons.Add(reason, 1)
		if mode != modeNormal && attempt > 0 {
			r.faults.Add(mode.String()+".refused_on_retry", 1)
		}
		r.oracle.Rejected(ref, reason)
		return
	}
	r.oracle.Unknown(ref)
}

// observe folds an answered call's duration into the moving average.
func (r *runner) observe(d time.Duration) {
	old := r.latency.Load()
	if old == 0 {
		r.latency.Store(int64(d))
		return
	}
	r.latency.Store((7*old + int64(d)) / 8)
}

// faultDelay is when an abort or timeout fires: uniformly up to twice the
// usual answer time, so some land before the commit and some after.
func (r *runner) faultDelay() time.Duration {
	avg := time.Duration(r.latency.Load())
	if avg <= 0 {
		avg = 5 * time.Millisecond
	}
	return time.Duration(1 + rand.Int64N(int64(2*avg))) //nolint:gosec // fault timing, not security
}

// Scenarios and their weights. Holds have their own sub-modes.
var scenarioWeights = []struct {
	name   string
	weight int
}{
	{"transfer", 30},
	{"retry_after_timeout", 10},
	{"duplicate_race", 10},
	{"client_abort", 10},
	{"hold", 30},
	{"fund", 4},
	{"key_reuse_probe", 6},
}

func pick(rng *rand.Rand) string {
	total := 0
	for _, s := range scenarioWeights {
		total += s.weight
	}
	n := rng.IntN(total)
	for _, s := range scenarioWeights {
		if n < s.weight {
			return s.name
		}
		n -= s.weight
	}
	return scenarioWeights[0].name
}

func (r *runner) work(ctx context.Context, w *wstate, start time.Time) {
	for ctx.Err() == nil {
		n := r.issued.Add(1)
		if r.cfg.Ops > 0 && n > int64(r.cfg.Ops) {
			return
		}
		if r.cfg.Ops <= 0 && time.Since(start) >= r.cfg.Duration {
			return
		}
		s := pick(w.rng)
		if s == "key_reuse_probe" && len(w.sent) == 0 {
			s = "transfer"
		}
		r.scenarios.Add(s, 1)
		switch s {
		case "transfer":
			r.transfer(ctx, w, s, modeNormal, 1)
		case "retry_after_timeout":
			r.transfer(ctx, w, s, modeTimeout, 1)
		case "client_abort":
			r.transfer(ctx, w, s, modeAbort, 1)
		case "duplicate_race":
			r.transfer(ctx, w, s, modeNormal, 2+w.rng.IntN(2))
		case "hold":
			r.hold(ctx, w)
		case "fund":
			r.topUp(ctx, w)
		case "key_reuse_probe":
			r.keyReuse(ctx, w)
		}
	}
}

func (r *runner) twoCustomers(w *wstate) (string, string) {
	i := w.rng.IntN(len(r.customers))
	j := w.rng.IntN(len(r.customers) - 1)
	if j >= i {
		j++
	}
	return r.customers[i], r.customers[j]
}

// transfer moves money between two customers with a fee to the hot income
// account, sent as copies concurrent copies with the same key.
func (r *runner) transfer(ctx context.Context, w *wstate, scenario string, mode attemptMode, copies int) {
	from, to := r.twoCustomers(w)
	amount := 100 + w.rng.Int64N(40_000)
	fee := []int64{0, 100, 250, 500}[w.rng.IntN(4)]
	legs := []Leg{
		{Account: from, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, Amount: amount + fee, Currency: currency},
		{Account: to, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, Amount: amount, Currency: currency},
	}
	if fee > 0 {
		legs = append(legs, Leg{Account: r.income, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, Amount: fee, Currency: currency})
	}
	ref := r.newRef()
	r.oracle.Begin(Op{Ref: ref, Kind: OpTransfer, Scenario: scenario, Legs: legs})
	req := &ledgerv1.PostRequest{Code: "transfer", Entries: toEntries(legs), Description: "prove " + scenario, ExternalRef: ref}
	send := r.postReqSender(req)
	if copies == 1 {
		r.do(ctx, ref, ref, 0, mode, send)
	} else {
		var wg sync.WaitGroup
		for c := range copies {
			wg.Add(1)
			go func() { defer wg.Done(); r.do(ctx, ref, ref, c, mode, send) }()
		}
		wg.Wait()
		r.faults.Add("duplicate_race.races", 1)
		if op, _ := r.oracle.Op(ref); op.State == StateAcked {
			r.faults.Add("duplicate_race.replays_returned", int64(op.Replays()))
		}
	}
	if op, _ := r.oracle.Op(ref); op.State == StateAcked && len(w.sent) < 64 {
		w.sent = append(w.sent, sentPost{ref: ref, key: ref, req: req})
	}
}

func (r *runner) topUp(ctx context.Context, w *wstate) {
	c := r.customers[w.rng.IntN(len(r.customers))]
	amount := 1_000 + w.rng.Int64N(100_000)
	legs := []Leg{
		{Account: r.settlement, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, Amount: amount, Currency: currency},
		{Account: c, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, Amount: amount, Currency: currency},
	}
	ref := r.newRef()
	r.oracle.Begin(Op{Ref: ref, Kind: OpFund, Scenario: "fund", Legs: legs})
	r.do(ctx, ref, ref, 0, r.randomMode(w), r.postSender("payment_in", ref, "prove top-up", legs))
}

func (r *runner) randomMode(w *wstate) attemptMode {
	switch n := w.rng.IntN(100); {
	case n < 15:
		return modeAbort
	case n < 30:
		return modeTimeout
	default:
		return modeNormal
	}
}

// keyReuse replays an acknowledged transfer's key: with the same body it
// must return the original answer, with a different body it must be
// refused with IDEMPOTENCY_KEY_REUSED (ADR-008 I4).
func (r *runner) keyReuse(ctx context.Context, w *wstate) {
	p := w.sent[w.rng.IntN(len(w.sent))]
	same := w.rng.IntN(2) == 0
	req := proto.Clone(p.req).(*ledgerv1.PostRequest)
	req.IdempotencyKey = p.key
	if !same {
		req.Description += " (changed)"
	}
	c, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	txn, err := r.money.Post(r.ctxMoney(c), req)
	probe := ReuseProbe{Ref: p.ref, SameBody: same}
	switch {
	case err != nil && retryable(err):
		return // no answer, no evidence either way
	case same && err == nil:
		r.oracle.Acked(p.ref, p.key, txn) // I4 compares it with the original
		probe.OK = txn.GetReplayed()
		probe.Outcome = "replayed=" + strconv.FormatBool(txn.GetReplayed())
	case same:
		probe.Outcome = "refused: " + reasonOf(err)
	case err == nil:
		probe.Outcome = "accepted a different body under a used key: txn " + txn.GetId()
	default:
		probe.OK = status.Code(err) == codes.AlreadyExists && ledgererr.Reason(err) == "IDEMPOTENCY_KEY_REUSED"
		probe.Outcome = status.Code(err).String() + " " + reasonOf(err)
	}
	r.oracle.AddProbe(probe)
}

// Hold sub-modes.
var holdModes = []struct {
	name   string
	weight int
}{
	{"settle_full", 22},
	{"settle_partial", 20},
	{"void", 20},
	{"expire", 18},
	{"expiry_race", 8},
	{"leave_open", 6},
}

func (r *runner) hold(ctx context.Context, w *wstate) {
	total := 0
	for _, m := range holdModes {
		total += m.weight
	}
	n := w.rng.IntN(total)
	mode := holdModes[0].name
	for _, m := range holdModes {
		if n < m.weight {
			mode = m.name
			break
		}
		n -= m.weight
	}
	r.scenarios.Add("hold."+mode, 1)

	cust := r.customers[w.rng.IntN(len(r.customers))]
	amount := 100 + w.rng.Int64N(30_000)
	legs := []Leg{
		{Account: cust, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, Amount: amount, Currency: currency},
		{Account: r.settlement, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, Amount: amount, Currency: currency},
	}
	if mode == "settle_full" {
		// A fee leg, so holds touch the hot account too. Only a two-leg hold
		// can be settled partially, so the other modes have none.
		fee := int64(150)
		legs[0].Amount += fee
		legs = append(legs, Leg{Account: r.income, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, Amount: fee, Currency: currency})
	}
	expiry := settleExpiry
	switch mode {
	case "expire":
		expiry = shortExpiryLo + time.Duration(w.rng.IntN(700))*time.Millisecond
	case "expiry_race":
		expiry = raceExpiry
	case "leave_open":
		expiry = longExpiry
	}
	expiresAt := time.Now().Add(expiry).Truncate(time.Microsecond)
	ref := r.newRef()
	r.oracle.Begin(Op{Ref: ref, Kind: OpHold, Scenario: "hold." + mode, Legs: legs, ExpiresAt: expiresAt})
	req := &ledgerv1.CreateHoldRequest{
		Code: "payment_out", Entries: toEntries(legs), Description: "prove hold " + mode,
		ExternalRef: ref, ExpiresAt: timestamppb.New(expiresAt),
	}
	r.do(ctx, ref, ref, 0, r.randomMode(w), func(c context.Context, key string) (*ledgerv1.Transaction, error) {
		q := proto.Clone(req).(*ledgerv1.CreateHoldRequest)
		q.IdempotencyKey = key
		return r.money.CreateHold(r.ctxMoney(c), q)
	})
	op, _ := r.oracle.Op(ref)
	if op.State != StateAcked {
		return
	}
	holdID := op.Acks[0].Txn.GetId()

	switch mode {
	case "settle_full":
		r.resolve(ctx, ref, holdID, OpSettle, 0, false, r.randomMode(w))
	case "settle_partial":
		r.resolve(ctx, ref, holdID, OpSettle, 1+w.rng.Int64N(amount), false, r.randomMode(w))
	case "void":
		r.resolve(ctx, ref, holdID, OpVoid, 0, false, r.randomMode(w))
	case "expiry_race":
		// Settle within 40 ms either side of the expiry: whichever wins,
		// the hold must be resolved once.
		jitter := time.Duration(w.rng.IntN(80)-40) * time.Millisecond
		time.Sleep(time.Until(expiresAt.Add(jitter)))
		sref := r.resolve(ctx, ref, holdID, OpSettle, 0, false, modeNormal)
		if o, _ := r.oracle.Op(sref); o.State == StateAcked {
			r.faults.Add("expiry_race.settle_won", 1)
		} else {
			r.faults.Add("expiry_race.expiry_won", 1)
		}
		return
	case "expire", "leave_open":
		return
	}
	// Try to resolve a resolved hold again: it must be refused (I5).
	if w.rng.IntN(2) == 0 {
		kind := OpVoid
		if mode == "void" {
			kind = OpSettle
		}
		r.resolve(ctx, ref, holdID, kind, 0, true, modeNormal)
		r.faults.Add("double_resolution_probe.sent", 1)
	}
}

// resolve settles or voids a hold and returns the operation's ref.
func (r *runner) resolve(ctx context.Context, holdRef, holdID string, kind OpKind, amount int64, probe bool, mode attemptMode) string {
	ref := r.newRef()
	scenario := "hold." + string(kind)
	if probe {
		scenario += "_probe"
	}
	r.oracle.Begin(Op{Ref: ref, Kind: kind, Scenario: scenario, Hold: holdRef, SettleAmount: amount, Probe: probe})
	var send sendFunc
	if kind == OpSettle {
		req := &ledgerv1.SettleHoldRequest{Code: "payment_out", Description: "prove settle", ExternalRef: ref, PendingId: holdID, AmountMinor: amount}
		send = func(c context.Context, key string) (*ledgerv1.Transaction, error) {
			q := proto.Clone(req).(*ledgerv1.SettleHoldRequest)
			q.IdempotencyKey = key
			return r.money.SettleHold(r.ctxMoney(c), q)
		}
	} else {
		req := &ledgerv1.VoidHoldRequest{Code: "payment_out", Description: "prove void", ExternalRef: ref, PendingId: holdID}
		send = func(c context.Context, key string) (*ledgerv1.Transaction, error) {
			q := proto.Clone(req).(*ledgerv1.VoidHoldRequest)
			q.IdempotencyKey = key
			return r.money.VoidHold(r.ctxMoney(c), q)
		}
	}
	r.do(ctx, ref, ref, 0, mode, send)
	return ref
}

// killWorker stops the ledger's background worker at random moments and
// restarts it after a short outage.
func (r *runner) killWorker(ctx context.Context) {
	rng := rand.New(rand.NewPCG(r.cfg.Seed, 999)) //nolint:gosec // seeded fault schedule, not security
	before := r.tgt.Worker.MidTick()
	defer func() { r.faults.Add("worker_kill.mid_tick", r.tgt.Worker.MidTick()-before) }()
	for {
		if !sleepCtx(ctx, time.Duration(300+rng.IntN(900))*time.Millisecond) {
			return
		}
		r.tgt.Worker.Stop()
		r.faults.Add("worker_kill.kills", 1)
		down := time.Duration(100+rng.IntN(500)) * time.Millisecond
		r.faults.Max("worker_kill.max_downtime_ms", down.Milliseconds())
		sleepCtx(ctx, down)
		r.tgt.Worker.Start()
		if ctx.Err() != nil {
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// limitSampler reads customer balances throughout the run (I6 is sampled
// during the run, not only at the end).
type limitSampler struct {
	r          *runner
	mu         sync.Mutex
	samples    int64
	violations []string
	minHead    int64
	haveMin    bool
}

func (s *limitSampler) run(ctx context.Context) {
	i := 0
	for sleepCtx(ctx, 15*time.Millisecond) {
		id := s.r.customers[i%len(s.r.customers)]
		i++
		c, cancel := context.WithTimeout(ctx, callTimeout)
		a, err := s.r.admin.GetAccount(s.r.ctxAdmin(c), &ledgerv1.GetAccountRequest{AccountId: id})
		cancel()
		if err != nil {
			continue
		}
		s.check(a)
	}
}

func (s *limitSampler) check(a *ledgerv1.Account) {
	head := a.GetPostedBalanceMinor() - a.GetPendingBalanceMinor() + a.GetOverdraftLimitMinor()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.samples++
	if !s.haveMin || head < s.minHead {
		s.minHead, s.haveMin = head, true
	}
	if head < 0 && len(s.violations) < 10 {
		s.violations = append(s.violations, fmt.Sprintf("%s posted=%d pending=%d overdraft=%d",
			a.GetCode(), a.GetPostedBalanceMinor(), a.GetPendingBalanceMinor(), a.GetOverdraftLimitMinor()))
	}
}
