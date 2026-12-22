package service

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
)

// The model half of the model-based saga test (TestSagaModel, in
// saga_model_world_test.go): what docs/design/payments.md says a payment
// does, as a few plain fields per payment and one function per event. It is
// written from the design note's tables (saga state table, pacs.002
// handling, recovery, failure table, limits), not from the service or the
// migrations, and knows nothing of either.

// Amounts in fils. The limits are the standard tier's.
const (
	sagaFundA       = 90_000_00
	sagaFundB       = 3_000_00
	sagaSingleLimit = 50_000_00
	sagaDailyLimit  = 100_000_00
)

type sagaKind string

const (
	opOutbound sagaKind = "outbound" // a new outbound payment
	opInternal sagaKind = "internal" // a new internal transfer
	opRetry    sagaKind = "retry"    // the same request, same key
	opReuse    sagaKind = "reuse"    // the same key, another request
	opReport   sagaKind = "report"   // a pacs.002
	opDecide   sagaKind = "decide"   // the rail decides and its pacs.002 is lost
	opReturn   sagaKind = "return"   // a pacs.004
	opAdvance  sagaKind = "advance"  // the clock passes every lease
	opRecover  sagaKind = "recover"  // one recovery pass
	opRace     sagaKind = "race"     // a recovery pass while an ACSC arrives
	opScreen   sagaKind = "screen"   // the payee's screening changes (Status: potential_match or clear)
)

// sagaOp is one step. Pay picks a payment counting back from the newest,
// modulo how many there are, so a sequence stays meaningful when steps are
// removed from it.
type sagaOp struct {
	Kind       sagaKind
	Pay        int
	Amt        int64
	FromB      bool // opInternal: B pays A
	Ledger     ledgerFault
	Rail       railMode
	Crash      string // a saga point the process dies at
	CustDown   bool   // customers does not answer the originator read
	CustRefuse bool   // customers refuses the originator
	Status     string // opReport, opDecide, opScreen
	Copies     int    // identical requests at once (0 or 1: one)
}

func (o sagaOp) copies() int { return max(o.Copies, 1) }

func (o sagaOp) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "{Kind: %q", o.Kind)
	for _, f := range []struct {
		name string
		set  bool
		v    any
	}{
		{"Pay", o.Pay != 0, o.Pay}, {"Amt", o.Amt != 0, o.Amt}, {"FromB", o.FromB, o.FromB},
		{"Ledger", o.Ledger != "", string(o.Ledger)}, {"Rail", o.Rail != "", string(o.Rail)}, {"Crash", o.Crash != "", o.Crash},
		{"CustDown", o.CustDown, o.CustDown},
		{"CustRefuse", o.CustRefuse, o.CustRefuse}, {"Status", o.Status != "", o.Status}, {"Copies", o.Copies != 0, o.Copies},
	} {
		if f.set {
			fmt.Fprintf(&b, ", %s: %#v", f.name, f.v)
		}
	}
	return b.String() + "}"
}

// mHold is what the ledger has of an outbound payment's hold.
type mHold string

const (
	holdNone    mHold = ""
	holdOpen    mHold = "open"
	holdSettled mHold = "settled"
	holdVoid    mHold = "void"
)

// mReturn is the return (pacs.004) of a settled payment.
type mReturn struct {
	amt     int64
	settled bool
	posted  bool // in the ledger
	touch   int
	stale   bool
}

// mPay is one payment as the model sees it.
type mPay struct {
	key      string
	outbound bool
	fromB    bool
	amt      int64

	state    string
	approved bool
	hold     mHold // outbound
	posted   bool  // internal: in the ledger
	rail     string
	// refused: its refusal is recorded. Held, it can only be voided; created,
	// refused after its hold because the payee changed, only rejected.
	refused bool
	// risk219: refused although the rail has it, which a crash right after
	// the send makes possible. The design accepts it (decision 68, issue
	// #219): the payment is voided, the rail may settle it, and the customer
	// is not charged. The model expects exactly that, and only this mark
	// excuses a payment from the checks it breaks.
	risk219 bool
	reason  string // API reason of a refusal
	touch   int    // order of the last change
	stale   bool   // unchanged since the clock last passed the lease

	keyDone  bool // completed or failed
	keyStale bool
	answered string // the state the stored answer carries

	ret *mReturn

	// The rail's side.
	railHas   bool   // it holds the payment
	railFinal string // ACSC or RJCT once decided
}

func (p *mPay) open() bool { return p.state == "held" || p.state == "sent" || p.state == "unknown" }

func (p *mPay) final() bool {
	return p.state == "settled" || p.state == "returned" || p.state == "voided" || p.state == "rejected"
}

type sagaModel struct {
	pays  []*mPay
	clock int
	// payeeBlocked: the payee of customer A's outbound payments is not
	// screened clear. It is checked before approval, and again by the
	// database when the hold is recorded.
	payeeBlocked bool
}

// Answers of a create or a retry.
const (
	ansOK          = "OK"
	ansUnavailable = "DEPENDENCY_UNAVAILABLE"
	ansInProgress  = "IDEMPOTENCY_KEY_IN_PROGRESS"
	ansReused      = "IDEMPOTENCY_KEY_REUSED"
	ansLimit       = "LIMIT_EXCEEDED"
	ansFunds       = "INSUFFICIENT_FUNDS"
	ansPayee       = "PAYEE_NOT_SCREENED"
)

func (m *sagaModel) touched(p *mPay) { m.clock++; p.touch, p.stale = m.clock, false }

func (m *sagaModel) move(p *mPay, to string) { p.state = to; m.touched(p) }

// balance is customer A's (or B's) posted balance and what is held of it.
func (m *sagaModel) balance(b bool) (posted, pending int64) {
	posted = sagaFundA
	if b {
		posted = sagaFundB
	}
	for _, p := range m.pays {
		mine := p.fromB == b
		switch {
		case !p.outbound && p.posted && mine:
			posted -= p.amt
		case !p.outbound && p.posted:
			posted += p.amt
		case p.outbound && mine && p.hold == holdOpen:
			pending += p.amt
		case p.outbound && mine && p.hold == holdSettled:
			posted -= p.amt
		}
		if p.outbound && mine && p.ret != nil && p.ret.posted {
			posted += p.ret.amt
		}
	}
	return posted, pending
}

func (m *sagaModel) available(b bool) int64 {
	posted, pending := m.balance(b)
	return posted - pending
}

// approvedToday is what counts towards the daily limit: approved payments
// not rejected or voided, in flight or not.
func (m *sagaModel) approvedToday(b bool) int64 {
	var n int64
	for _, p := range m.pays {
		if p.fromB == b && p.approved && p.state != "rejected" && p.state != "voided" {
			n += p.amt
		}
	}
	return n
}

func (m *sagaModel) refuse(p *mPay, reason string) string {
	m.move(p, "rejected")
	p.reason, p.keyDone = reason, true
	return reason
}

// attempt is one run of the saga by whoever holds the key: the request
// itself, a retry after the lease, or recovery. It returns the answer.
func (m *sagaModel) attempt(p *mPay, o sagaOp) string {
	if p.state == "created" {
		if p.refused {
			// Refused after its hold by an earlier attempt: nobody is asked
			// again, even if the payee is clear by now (decision 69).
			if !m.release(p, o.Ledger) {
				return ansUnavailable
			}
			return m.refuse(p, ansPayee)
		}
		if !p.approved {
			switch {
			case p.outbound && m.payeeBlocked:
				return m.refuse(p, ansPayee) // checked before the limits
			case !p.outbound && o.Ledger == ledgerDown:
				return ansUnavailable // the creditor account is read first
			case p.amt > sagaSingleLimit:
				return m.refuse(p, ansLimit)
			case o.Ledger == ledgerDown:
				return ansUnavailable // the decision reads the ledger
			case m.approvedToday(p.fromB)+p.amt > sagaDailyLimit:
				return m.refuse(p, ansLimit)
			}
			p.approved = true
		}
		if o.Ledger == ledgerDown || o.Ledger == ledgerNoWrites {
			return ansUnavailable
		}
		done := p.posted || p.hold != holdNone // the ledger answers from its record
		if !done && m.available(p.fromB) < p.amt {
			return m.refuse(p, ansFunds)
		}
		if !p.outbound {
			p.posted = true
			if o.Ledger == ledgerLost {
				return ansUnavailable
			}
			m.move(p, "settled")
			p.keyDone, p.answered = true, "settled"
			return ansOK
		}
		if !done {
			p.hold = holdOpen
		}
		if o.Ledger == ledgerLost || o.Crash == "after_hold" {
			return ansUnavailable
		}
		if m.payeeBlocked {
			// The payee changed after the approval: the hold is not recorded.
			// The refusal is, with the hold, before the hold is released.
			p.refused = true
			m.touched(p)
			if o.Crash == "after_refusal" || !m.release(p, o.Ledger) {
				return ansUnavailable
			}
			return m.refuse(p, ansPayee)
		}
		m.move(p, "held")
	}
	if p.state == "held" {
		// A refusal is recorded first; then the hold is released.
		refuse := func() bool {
			if !p.refused {
				p.refused, p.risk219 = true, p.railHas
				m.touched(p)
				if o.Crash == "after_refusal" {
					return false
				}
			}
			if !m.release(p, o.Ledger) {
				return false
			}
			m.move(p, "voided")
			return true
		}
		switch {
		case p.refused: // by an earlier attempt: nobody is asked again
			if !refuse() {
				return ansUnavailable
			}
		case p.rail == "ACSC" || p.rail == "RJCT":
			if !m.finish(p, o.Ledger) {
				return ansUnavailable
			}
		default:
			if o.Crash == "before_send" || o.CustDown {
				return ansUnavailable
			}
			if o.CustRefuse {
				if !refuse() {
					return ansUnavailable
				}
				break
			}
			answer := m.submit(p, o.Rail)
			if o.Crash == "after_send" {
				return ansUnavailable
			}
			switch answer {
			case "accepted":
				m.move(p, "sent")
			case "none":
				m.move(p, "unknown")
			case "refused": // the rail never had it
				if !refuse() {
					return ansUnavailable
				}
			}
		}
	}
	p.keyDone, p.answered = true, p.state
	return ansOK
}

// submit is one pacs.008 at the rail. A rail that has the payment answers
// 202 to every copy; one that refused the message may take the next copy.
func (m *sagaModel) submit(p *mPay, mode railMode) string {
	switch mode {
	case railTimeoutHas:
		p.railHas = true
		return "none"
	case railTimeoutLost:
		return "none"
	case railDrop:
		return "accepted"
	case railRefuse:
		if !p.railHas {
			return "refused"
		}
		return "accepted"
	}
	p.railHas = true
	return "accepted"
}

// release voids the hold; false if the ledger's answer did not arrive.
func (m *sagaModel) release(p *mPay, f ledgerFault) bool {
	if f == ledgerDown || f == ledgerNoWrites {
		return false
	}
	p.hold = holdVoid
	return f != ledgerLost && f != ledgerVoidLost
}

// finish acts on the rail's recorded final status.
func (m *sagaModel) finish(p *mPay, f ledgerFault) bool {
	if p.rail == "RJCT" {
		if !m.release(p, f) {
			return false
		}
		m.move(p, "voided")
		return true
	}
	if f == ledgerDown || f == ledgerNoWrites {
		return false
	}
	p.hold = holdSettled
	if f == ledgerLost {
		return false
	}
	m.move(p, "settled")
	return true
}

// report is a pacs.002 (the design's "pacs.002 handling" table). ok is
// false when the ledger did not answer and the rest is left to recovery.
func (m *sagaModel) report(p *mPay, st string, f ledgerFault) (result StatusResult, ok bool) {
	final := st == "ACSC" || st == "RJCT"
	switch p.state {
	case "created", "rejected":
		return StatusIncident, true
	case "settled", "returned":
		switch st {
		case "ACSC":
			return StatusDuplicate, true
		case "RJCT":
			return StatusIncident, true
		}
		return StatusStale, true
	case "voided":
		switch {
		case st == "ACSC":
			return StatusIncident, true
		case st == "RJCT" && p.rail == "RJCT":
			return StatusDuplicate, true
		}
		return StatusStale, true
	}
	if p.refused { // as once it is voided
		if st == "ACSC" {
			return StatusIncident, true
		}
		return StatusStale, true
	}
	if p.rail == "ACSC" || p.rail == "RJCT" {
		switch {
		case st == p.rail:
			return StatusDuplicate, m.finish(p, f)
		case final:
			return StatusIncident, true
		}
		return StatusStale, true
	}
	if final {
		p.rail = st
		m.touched(p)
		return StatusApplied, m.finish(p, f)
	}
	result = StatusApplied
	if p.rail == st {
		result = StatusDuplicate
	} else {
		p.rail = st
		m.touched(p)
	}
	if p.state != "sent" {
		m.move(p, "sent") // the rail has it and is working on it
	}
	return result, true
}

// giveBack is a pacs.004 of amt for p.
func (m *sagaModel) giveBack(p *mPay, amt int64, f ledgerFault) ReturnResult {
	if p.state != "settled" && p.state != "returned" {
		return ReturnIncident
	}
	if p.ret == nil {
		if amt > p.amt {
			return ReturnIncident
		}
		m.clock++
		p.ret = &mReturn{amt: amt, touch: m.clock}
	}
	switch {
	case p.ret.amt != amt:
		return ReturnIncident
	case p.ret.settled:
		return ReturnDuplicate
	case !m.finishReturn(p, f):
		return ReturnStored
	}
	return ReturnApplied
}

func (m *sagaModel) finishReturn(p *mPay, f ledgerFault) bool {
	if f == ledgerDown || f == ledgerNoWrites {
		return false
	}
	p.ret.posted = true
	if f == ledgerLost {
		return false
	}
	p.ret.settled = true
	m.move(p, "returned")
	return true
}

// advance passes every lease held now.
func (m *sagaModel) advance() {
	for _, p := range m.pays {
		p.stale, p.keyStale = true, true
		if p.ret != nil {
			p.ret.stale = true
		}
	}
}

// recover is one recovery pass: open payments unchanged for longer than the
// lease, oldest first, one step each; then answers never stored.
func (m *sagaModel) recover(o sagaOp) {
	type item struct {
		touch int
		run   func()
	}
	var work []item
	for _, p := range m.pays {
		if p.ret != nil && !p.ret.settled && p.ret.stale {
			work = append(work, item{p.ret.touch, func() { m.finishReturn(p, o.Ledger) }})
		}
		if !p.stale || p.final() {
			continue
		}
		work = append(work, item{p.touch, func() {
			if p.state == "sent" || p.state == "unknown" {
				m.poll(p, o)
				return
			}
			if p.keyDone || !p.keyStale {
				return // someone else holds the lease
			}
			p.keyStale = false
			m.attempt(p, o)
		}})
	}
	slices.SortFunc(work, func(a, b item) int { return a.touch - b.touch })
	for _, w := range work {
		w.run()
	}
	for _, p := range m.pays {
		if !p.keyDone && p.keyStale && p.outbound && p.state != "created" && p.state != "held" {
			p.keyDone, p.answered = true, p.state
		}
	}
}

// poll is recovery's step for a payment the rail may have.
func (m *sagaModel) poll(p *mPay, o sagaOp) {
	switch {
	case p.rail == "ACSC" || p.rail == "RJCT":
		m.finish(p, o.Ledger)
	case p.state == "sent":
		m.move(p, "unknown")
	case o.CustDown || o.CustRefuse: // stays unknown; the rail may have it
	default:
		if m.submit(p, o.Rail) == "accepted" {
			m.move(p, "sent")
		}
	}
}

// sagaTransitions are the moves the design allows ("Payment state
// machine"), kind and "from>to".
var sagaTransitions = map[string]bool{
	"internal created>settled": true, "internal created>rejected": true,
	"outbound created>held": true, "outbound created>rejected": true,
	"outbound held>sent": true, "outbound held>unknown": true, "outbound held>voided": true, "outbound held>settled": true,
	"outbound sent>settled": true, "outbound sent>unknown": true, "outbound sent>voided": true,
	"outbound unknown>sent": true, "outbound unknown>settled": true, "outbound unknown>voided": true,
	"outbound settled>returned": true,
	"return created>settled":    true, "return created>rejected": true,
}

func pick[T any](r *rand.Rand, xs ...T) T { return xs[r.IntN(len(xs))] }

// genSaga is one random sequence of n steps.
func genSaga(r *rand.Rand, n int) []sagaOp {
	fault := func() ledgerFault {
		if r.IntN(4) > 0 {
			return ledgerOK
		}
		return pick(r, ledgerDown, ledgerNoWrites, ledgerLost, ledgerVoidLost)
	}
	mode := func() railMode {
		if r.IntN(2) == 0 {
			return railAccept
		}
		return pick(r, railDrop, railTimeoutHas, railTimeoutLost, railRefuse)
	}
	amount := func() int64 {
		switch r.IntN(12) {
		case 0:
			return sagaSingleLimit + 1
		case 1, 2, 3:
			return int64(15_000_00 + r.IntN(30_000_00)) // a few of these fill the day
		}
		return int64(1 + r.IntN(900_00))
	}
	// saga adds what can go wrong in a run of the saga.
	saga := func(o sagaOp) sagaOp {
		o.Rail = mode()
		switch r.IntN(8) {
		case 0, 1:
			o.Crash = pick(r, "after_hold", "before_send", "after_send", "after_refusal")
		case 2:
			o.CustDown = true
		case 3, 4:
			o.Ledger = pick(r, ledgerDown, ledgerNoWrites, ledgerLost, ledgerVoidLost)
		}
		if !o.CustDown && r.IntN(6) == 0 {
			o.CustRefuse = true // on its own or with a fault above
		}
		return o
	}
	ops := make([]sagaOp, 0, n)
	blocked := false // the payee, as the steps so far left it
	for len(ops) < n {
		o := sagaOp{Pay: r.IntN(4)} // mostly the newest, which still move
		if r.IntN(5) == 0 {
			o.Pay = r.IntN(64)
		}
		switch w := r.IntN(100); {
		case w < 18:
			o = saga(sagaOp{Kind: opOutbound, Amt: amount()})
			if o.Crash == "" && o.Ledger == "" && !o.CustDown && r.IntN(4) == 0 {
				o.Copies = 4
			}
		case w < 28:
			o = sagaOp{Kind: opInternal, Amt: amount(), FromB: r.IntN(3) == 0, Ledger: fault()}
			if o.Ledger == "" && r.IntN(4) == 0 {
				o.Copies = 4
			}
		case w < 38:
			o.Kind = opRetry
			o = saga(o)
		case w < 40:
			o.Kind = opReuse
		case w < 42:
			blocked = !blocked
			o = sagaOp{Kind: opScreen, Status: "clear"}
			if blocked {
				o.Status = "potential_match"
			}
		case w < 62:
			o.Kind, o.Status, o.Ledger = opReport, pick(r, "ACSC", "ACSC", "RJCT", "PDNG", "ACCP"), fault()
			if o.Ledger == "" && r.IntN(4) == 0 {
				o.Copies = 4
			}
		case w < 66:
			o.Kind, o.Status = opDecide, pick(r, "ACSC", "ACSC", "RJCT")
		case w < 74:
			o.Kind, o.Amt, o.Ledger = opReturn, pick(r, int64(0), 0, 0, 1, 1, -1), fault()
			if o.Ledger == "" && r.IntN(4) == 0 {
				o.Copies = 4
			}
		case w < 84:
			o = sagaOp{Kind: opAdvance}
		case w < 96:
			o = saga(sagaOp{Kind: opRecover})
		default:
			o.Kind = opRace
		}
		ops = append(ops, o)
	}
	return ops
}

// shrink returns a shorter sequence that still fails, removing ever smaller
// runs of steps, within budget tries.
func shrink(ops []sagaOp, budget int, fails func([]sagaOp) bool) []sagaOp {
	for size := max(len(ops)/2, 1); budget > 0; {
		removed := false
		for i := 0; i+size <= len(ops) && budget > 0; {
			budget--
			if cand := slices.Delete(slices.Clone(ops), i, i+size); fails(cand) {
				ops, removed = cand, true
			} else {
				i += size
			}
		}
		if !removed {
			if size == 1 {
				break
			}
			size = max(size/2, 1)
		}
	}
	return ops
}
