// Package prove is the proof harness (ADR-008). It drives the ledger through
// its public gRPC API, injects faults, records every request it sends and
// every answer it gets, and at the end checks the ADR-008 invariants against
// its own record rather than against the ledger's claims about itself.
//
// The record is the Oracle. It never reads the ledger: it is told what the
// harness intended (the entries of each request, built from the harness's
// own random choices) and what the ledger acknowledged, and from that alone
// it computes the balance every account should have. The checks then read
// the ledger from outside (GetAccount, ListEntries and, when a read-only
// auditor connection is available, plain SELECTs) and compare.
package prove

import (
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
)

// OpKind is what a logical operation does.
type OpKind string

// The operations the harness sends.
const (
	OpFund     OpKind = "fund"     // payment_in: settlement -> customer
	OpTransfer OpKind = "transfer" // transfer: customer -> customer, fee to the hot income account
	OpHold     OpKind = "hold"     // payment_out hold: customer -> settlement (and fee)
	OpSettle   OpKind = "settle"   // settle a hold, full or partial
	OpVoid     OpKind = "void"     // void a hold
)

// OpState is what the harness knows about an operation's outcome.
type OpState string

// Outcomes. Unknown means every attempt ended without an answer.
const (
	StatePending  OpState = "pending"
	StateAcked    OpState = "acked"
	StateRejected OpState = "rejected"
	StateUnknown  OpState = "unknown"
)

// Leg is one entry the harness intends a request to record.
type Leg struct {
	Account  string
	Side     ledgerv1.EntrySide
	Amount   int64
	Currency string
}

// Ack is one acknowledged answer and the key it was sent with.
type Ack struct {
	Txn *ledgerv1.Transaction
	Key string
}

// Op is one logical operation: one intent, however many times it was sent.
// Its Ref travels as the request's external_ref, which is how the checks
// find it in the ledger.
type Op struct {
	Ref      string
	Kind     OpKind
	Scenario string
	// Probe marks an operation the harness expects the ledger to refuse
	// (settling an expired or already resolved hold).
	Probe bool
	// Legs are the intended entries, for fund, transfer and hold.
	Legs []Leg
	// Hold is the Ref of the hold a settle or void resolves.
	Hold string
	// SettleAmount is a partial settle's amount; 0 settles the full hold.
	SettleAmount int64
	// ExpiresAt is a hold's expiry; zero means none.
	ExpiresAt time.Time

	State    OpState
	Reason   string
	Keys     []string
	Acks     []Ack
	Attempts int
}

// TxnIDs returns the distinct transaction ids the ledger acknowledged for
// the operation. More than one means it was recorded more than once.
func (o *Op) TxnIDs() []string {
	seen := map[string]bool{}
	var ids []string
	for _, a := range o.Acks {
		if !seen[a.Txn.GetId()] {
			seen[a.Txn.GetId()] = true
			ids = append(ids, a.Txn.GetId())
		}
	}
	return ids
}

// Replays counts the acknowledgements that said replayed = true.
func (o *Op) Replays() int {
	n := 0
	for _, a := range o.Acks {
		if a.Txn.GetReplayed() {
			n++
		}
	}
	return n
}

// AccountModel is the harness's description of an account it opened.
type AccountModel struct {
	ID        string
	Code      string
	Type      ledgerv1.AccountType
	Class     ledgerv1.AccountClass
	Currency  string
	Limited   bool // DEBITS_WITHIN_CREDITS
	Overdraft int64
	Hot       bool
}

// creditNormal says whether credits increase the account's balance.
func (a *AccountModel) creditNormal() bool {
	return a.Type != ledgerv1.AccountType_ACCOUNT_TYPE_ASSET && a.Type != ledgerv1.AccountType_ACCOUNT_TYPE_EXPENSE
}

// Effect is what an entry does to the account's balance in its natural
// direction.
func (a *AccountModel) Effect(side ledgerv1.EntrySide, amount int64) int64 {
	if (side == ledgerv1.EntrySide_ENTRY_SIDE_CREDIT) == a.creditNormal() {
		return amount
	}
	return -amount
}

// Balance is an account's posted balance and the money held on it, both as
// GetAccount reports them (pending is the holds on the outflow side).
type Balance struct {
	Posted  int64
	Pending int64
}

// ReuseProbe is one replay of an acknowledged key (ADR-008 I4).
type ReuseProbe struct {
	Ref      string
	SameBody bool
	// OK: a same-body replay returned the original answer with replayed
	// set, or a different body was refused with IDEMPOTENCY_KEY_REUSED.
	OK      bool
	Outcome string
}

// Oracle is the harness's own record. It is safe for concurrent use.
type Oracle struct {
	mu       sync.Mutex
	accounts map[string]*AccountModel
	accOrder []string
	ops      map[string]*Op
	opOrder  []string
	probes   []ReuseProbe

	// DoubleCountReplays is a negative control: the oracle applies an
	// operation once more for every replayed acknowledgement, which is
	// wrong, so I2 must fail.
	DoubleCountReplays bool
}

// NewOracle returns an empty record.
func NewOracle() *Oracle {
	return &Oracle{accounts: map[string]*AccountModel{}, ops: map[string]*Op{}}
}

// AddAccount records an account the harness opened.
func (o *Oracle) AddAccount(a AccountModel) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.accounts[a.ID]; !ok {
		o.accOrder = append(o.accOrder, a.ID)
	}
	cp := a
	o.accounts[a.ID] = &cp
}

// Accounts returns the accounts in the order they were opened.
func (o *Oracle) Accounts() []AccountModel {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]AccountModel, 0, len(o.accOrder))
	for _, id := range o.accOrder {
		out = append(out, *o.accounts[id])
	}
	return out
}

// Account returns one account's model.
func (o *Oracle) Account(id string) (AccountModel, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	a, ok := o.accounts[id]
	if !ok {
		return AccountModel{}, false
	}
	return *a, true
}

// Begin records an operation before its first request is sent.
func (o *Oracle) Begin(op Op) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.ops[op.Ref]; ok {
		panic("prove: duplicate op ref " + op.Ref)
	}
	cp := op
	cp.State = StatePending
	o.ops[op.Ref] = &cp
	o.opOrder = append(o.opOrder, op.Ref)
}

// Sent records one attempt with key.
func (o *Oracle) Sent(ref, key string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	op := o.ops[ref]
	op.Attempts++
	for _, k := range op.Keys {
		if k == key {
			return
		}
	}
	op.Keys = append(op.Keys, key)
}

// Acked records an acknowledged answer. A copy of txn is kept.
func (o *Oracle) Acked(ref, key string, txn *ledgerv1.Transaction) {
	o.mu.Lock()
	defer o.mu.Unlock()
	op := o.ops[ref]
	op.State = StateAcked
	op.Reason = ""
	op.Acks = append(op.Acks, Ack{Txn: proto.Clone(txn).(*ledgerv1.Transaction), Key: key})
}

// Rejected records a definite refusal, unless another copy of the same
// operation was already acknowledged.
func (o *Oracle) Rejected(ref, reason string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	op := o.ops[ref]
	if op.State == StateAcked {
		return
	}
	op.State = StateRejected
	op.Reason = reason
}

// Unknown records that no attempt got an answer.
func (o *Oracle) Unknown(ref string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	op := o.ops[ref]
	if op.State == StatePending {
		op.State = StateUnknown
	}
}

// AddProbe records an I4 probe.
func (o *Oracle) AddProbe(p ReuseProbe) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.probes = append(o.probes, p)
}

// Probes returns the I4 probes.
func (o *Oracle) Probes() []ReuseProbe {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]ReuseProbe(nil), o.probes...)
}

// Op returns a copy of an operation.
func (o *Oracle) Op(ref string) (Op, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	op, ok := o.ops[ref]
	if !ok {
		return Op{}, false
	}
	return copyOp(op), true
}

// Ops returns copies of every operation in the order they began.
func (o *Oracle) Ops() []Op {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]Op, 0, len(o.opOrder))
	for _, ref := range o.opOrder {
		out = append(out, copyOp(o.ops[ref]))
	}
	return out
}

func copyOp(op *Op) Op {
	cp := *op
	cp.Legs = append([]Leg(nil), op.Legs...)
	cp.Keys = append([]string(nil), op.Keys...)
	cp.Acks = append([]Ack(nil), op.Acks...)
	return cp
}

// HoldOutcome is how the oracle expects a hold to have ended.
type HoldOutcome string

// Hold outcomes.
const (
	HoldOpen    HoldOutcome = "open"
	HoldSettled HoldOutcome = "settled"
	HoldVoided  HoldOutcome = "voided"
	HoldExpired HoldOutcome = "expired"
)

// HoldView is the oracle's view of one hold.
type HoldView struct {
	Ref         string
	Amount      int64 // the customer leg
	ExpiresAt   time.Time
	Outcome     HoldOutcome
	Resolutions []string // refs of counted settles and voids
	Settled     int64    // amount settled, from the harness's own request
}

// Holds works out every counted hold's outcome at time now (see Expected
// for counted and landed).
func (o *Oracle) Holds(now time.Time, landed func(ref string) bool) []HoldView {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.holdsLocked(now, landed)
}

func counted(op *Op, landed func(string) bool) bool {
	switch op.State {
	case StateAcked:
		return true
	case StateUnknown:
		return landed != nil && landed(op.Ref)
	default:
		return false
	}
}

func (o *Oracle) holdsLocked(now time.Time, landed func(string) bool) []HoldView {
	byHold := map[string][]*Op{}
	for _, ref := range o.opOrder {
		op := o.ops[ref]
		if (op.Kind == OpSettle || op.Kind == OpVoid) && counted(op, landed) {
			byHold[op.Hold] = append(byHold[op.Hold], op)
		}
	}
	var out []HoldView
	for _, ref := range o.opOrder {
		h := o.ops[ref]
		if h.Kind != OpHold || !counted(h, landed) {
			continue
		}
		v := HoldView{Ref: h.Ref, ExpiresAt: h.ExpiresAt, Amount: h.Legs[0].Amount, Outcome: HoldOpen}
		rs := byHold[h.Ref]
		for _, r := range rs {
			v.Resolutions = append(v.Resolutions, r.Ref)
		}
		switch {
		case len(rs) > 0 && rs[0].Kind == OpSettle:
			v.Outcome = HoldSettled
			v.Settled = rs[0].SettleAmount
			if v.Settled == 0 {
				v.Settled = v.Amount
			}
		case len(rs) > 0:
			v.Outcome = HoldVoided
		case !h.ExpiresAt.IsZero() && !h.ExpiresAt.After(now):
			v.Outcome = HoldExpired
		}
		out = append(out, v)
	}
	return out
}

// Expected computes, from the harness's record alone, the balance every
// account should have at time now. Holds whose expiry has passed and that
// the harness never resolved count as released. An acknowledged operation
// counts once however often it was acknowledged; an operation whose every
// attempt went unanswered counts once if landed says it is in the ledger,
// otherwise not at all (ADR-008 I3: at most once). landed may be nil.
func (o *Oracle) Expected(now time.Time, landed func(ref string) bool) map[string]Balance {
	o.mu.Lock()
	defer o.mu.Unlock()
	bal := map[string]Balance{}
	for _, id := range o.accOrder {
		bal[id] = Balance{}
	}
	post := func(legs []Leg, times int64) {
		for _, l := range legs {
			a, ok := o.accounts[l.Account]
			if !ok {
				continue
			}
			b := bal[l.Account]
			b.Posted += a.Effect(l.Side, l.Amount) * times
			bal[l.Account] = b
		}
	}
	hold := func(legs []Leg) {
		for _, l := range legs {
			a, ok := o.accounts[l.Account]
			if !ok {
				continue
			}
			if a.Effect(l.Side, l.Amount) < 0 { // the outflow side carries the hold
				b := bal[l.Account]
				b.Pending += l.Amount
				bal[l.Account] = b
			}
		}
	}
	for _, ref := range o.opOrder {
		op := o.ops[ref]
		if (op.Kind != OpFund && op.Kind != OpTransfer) || !counted(op, landed) {
			continue
		}
		times := int64(1)
		if o.DoubleCountReplays {
			times += int64(op.Replays())
		}
		post(op.Legs, times)
	}
	for _, v := range o.holdsLocked(now, landed) {
		h := o.ops[v.Ref]
		switch v.Outcome {
		case HoldOpen:
			hold(h.Legs)
		case HoldSettled:
			post(SettleLegs(h.Legs, o.ops[v.Resolutions[0]].SettleAmount), 1)
		case HoldVoided, HoldExpired:
		}
	}
	return bal
}

// SettleLegs is what settling a hold for amount (0 = full) should post: the
// hold's legs, or for a partial settle both legs at the amount.
func SettleLegs(hold []Leg, amount int64) []Leg {
	out := append([]Leg(nil), hold...)
	if amount == 0 {
		return out
	}
	for i := range out {
		out[i].Amount = amount
	}
	return out
}

// sortedKeys returns m's keys in order, for stable reports.
func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
