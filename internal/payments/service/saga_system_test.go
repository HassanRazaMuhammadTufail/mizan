package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
)

// The running system the saga tests share (refusal_integration_test.go,
// saga_known_gaps_test.go): the real payments service over gRPC, the real
// ledger and customers services, three Postgres databases, a scripted rail, a
// clock, and faults switched on for one step at a time.

// A ledgerFault is what the ledger does to every call of one step.
type ledgerFault string

const (
	ledgerOK ledgerFault = ""
	// ledgerDown: no call is answered and nothing happens.
	ledgerDown ledgerFault = "down"
	// ledgerNoWrites: reads work, a posting or hold never arrives.
	ledgerNoWrites ledgerFault = "no-writes"
	// ledgerLost: a posting or hold commits and its answer is lost.
	ledgerLost ledgerFault = "answer-lost"
	// ledgerVoidLost: only a release's answer is lost.
	ledgerVoidLost ledgerFault = "void-answer-lost"
)

// A railMode is how the rail answers every submission of one step.
type railMode string

const (
	railAccept      railMode = "accept"       // 202, and it has the payment
	railDrop        railMode = "drop"         // 202, and it forgets the payment
	railTimeoutHas  railMode = "timeout-has"  // no answer, and it has the payment
	railTimeoutLost railMode = "timeout-lost" // no answer, and it never got it
	railRefuse      railMode = "refuse"       // 4xx: refused outright
)

// sagaLedger is the real ledger client with a fault for every call.
type sagaLedger struct {
	Ledger
	fault atomic.Pointer[ledgerFault]
	// newIDs is the negative control: a hold or posting sent again goes out
	// under a new payment id, so the ledger cannot tell it is a repeat.
	newIDs atomic.Bool
	asked  sync.Map // uuid.UUID, while newIDs
}

func (l *sagaLedger) now() ledgerFault {
	if f := l.fault.Load(); f != nil {
		return *f
	}
	return ledgerOK
}

func (l *sagaLedger) write(id uuid.UUID, f func(uuid.UUID) (uuid.UUID, error)) (uuid.UUID, error) {
	fault := l.now()
	if fault == ledgerDown || fault == ledgerNoWrites {
		return uuid.Nil, status.Error(codes.Unavailable, "saga model: the ledger is down")
	}
	if l.newIDs.Load() {
		if _, again := l.asked.LoadOrStore(id, true); again {
			id = uuid.New()
		}
	}
	out, err := f(id)
	if err == nil && fault == ledgerLost {
		return uuid.Nil, status.Error(codes.Unavailable, "saga model: the ledger's answer was lost")
	}
	return out, err
}

func (l *sagaLedger) GetAccount(ctx context.Context, actor string, id uuid.UUID) (ledgerclient.Account, error) {
	if l.now() == ledgerDown {
		return ledgerclient.Account{}, status.Error(codes.Unavailable, "saga model: the ledger is down")
	}
	return l.Ledger.GetAccount(ctx, actor, id)
}

func (l *sagaLedger) PostTransfer(ctx context.Context, actor string, t ledgerclient.Transfer) (uuid.UUID, error) {
	return l.write(t.PaymentID, func(id uuid.UUID) (uuid.UUID, error) {
		t.PaymentID = id
		return l.Ledger.PostTransfer(ctx, actor, t)
	})
}

func (l *sagaLedger) CreateHold(ctx context.Context, actor string, h ledgerclient.Hold) (uuid.UUID, error) {
	return l.write(h.PaymentID, func(id uuid.UUID) (uuid.UUID, error) {
		h.PaymentID = id
		return l.Ledger.CreateHold(ctx, actor, h)
	})
}

func (l *sagaLedger) SettleHold(ctx context.Context, actor string, r ledgerclient.Resolve) (uuid.UUID, error) {
	return l.write(r.PaymentID, func(uuid.UUID) (uuid.UUID, error) { return l.Ledger.SettleHold(ctx, actor, r) })
}

func (l *sagaLedger) VoidHold(ctx context.Context, actor string, r ledgerclient.Resolve) (uuid.UUID, error) {
	id, err := l.write(r.PaymentID, func(uuid.UUID) (uuid.UUID, error) { return l.Ledger.VoidHold(ctx, actor, r) })
	if err == nil && l.now() == ledgerVoidLost {
		return uuid.Nil, status.Error(codes.Unavailable, "saga model: the ledger's answer was lost")
	}
	return id, err
}

func (l *sagaLedger) PostPayment(ctx context.Context, actor string, p ledgerclient.Posting) (uuid.UUID, error) {
	return l.write(p.PaymentID, func(uuid.UUID) (uuid.UUID, error) { return l.Ledger.PostPayment(ctx, actor, p) })
}

// sagaRail is a scripted rail: it answers every submission of a step the
// same way and keeps what it was sent. Like the simulator it knows a
// payment by its UETR and answers 202 to a copy of one it has.
type sagaRail struct {
	mu   sync.Mutex
	mode railMode
	has  map[string]bool                      // by UETR
	sent map[string][]iso20022.CreditTransfer // by end-to-end id
}

func newSagaRail() *sagaRail {
	return &sagaRail{has: map[string]bool{}, sent: map[string][]iso20022.CreditTransfer{}}
}

func (r *sagaRail) Submit(_ context.Context, body []byte) (railclient.Outcome, error) {
	ct, err := iso20022.ParseCreditTransfer(body)
	if err != nil {
		return railclient.Refused, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent[ct.EndToEndID] = append(r.sent[ct.EndToEndID], ct)
	refused := errors.New("saga model: refused")
	noAnswer := errors.New("saga model: no answer")
	switch r.mode {
	case railRefuse:
		if r.has[ct.UETR] {
			return railclient.Accepted, nil
		}
		return railclient.Refused, refused
	case railTimeoutLost:
		return railclient.Unknown, noAnswer
	case railTimeoutHas:
		r.has[ct.UETR] = true
		return railclient.Unknown, noAnswer
	case railDrop:
		return railclient.Accepted, nil
	}
	r.has[ct.UETR] = true
	return railclient.Accepted, nil
}

func (r *sagaRail) SubmitReturn(context.Context, []byte) (railclient.Outcome, int, error) {
	return railclient.Unknown, 0, errors.New("saga model: no pacs.004 is expected")
}

// holds reports whether the rail has the payment.
func (r *sagaRail) holds(uetr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.has[uetr]
}

func (r *sagaRail) set(m railMode) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mode = m
}

// sagaSystem is the running services every sequence shares.
type sagaSystem struct {
	*env
	ledgerFaults *sagaLedger
	script       *sagaRail
	crashAt      atomic.Pointer[string]
	// staleSince is the clock: payments last changed before it are past
	// their lease (microseconds).
	staleSince atomic.Int64
}

func newSagaSystem(t *testing.T) *sagaSystem {
	t.Helper()
	y := &sagaSystem{script: newSagaRail()}
	y.env = newEnv(t, func(e *env, d *Deps) {
		e.originators = &originatorSwitch{Customers: d.Customers}
		d.Customers = e.originators
		y.ledgerFaults = &sagaLedger{Ledger: d.Ledger}
		d.Ledger = y.ledgerFaults
		d.Rail = y.script
		d.RailConfig = RailConfig{BIC: mizanBIC, SettlementAccountID: uuid.MustParse(e.settlement)}
	})
	y.svc.crash = func(point string) bool { p := y.crashAt.Load(); return p != nil && *p == point }
	y.svc.now = func() time.Time { return time.UnixMicro(y.staleSince.Load()).Add(testLease) }
	// The fraud rules have their own tests; here they would refuse most
	// sequences after a few payments.
	y.useFraudRules(t, func(c *fraud.Config) {
		c.NewPayeeCap.Enabled, c.NewPayeeAmount.Enabled, c.CoolingOffFirst.Enabled = false, false, false
		c.Velocity.Enabled, c.NearLimit.Enabled, c.DormantDrain.Enabled = false, false, false
	})
	return y
}

// passLease moves the clock so that everything written so far is past its
// lease, and nothing written later is.
func (y *sagaSystem) passLease(ctx context.Context) error {
	var now time.Time
	if err := y.pdb.Super.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	y.staleSince.Store(now.UnixMicro())
	return nil
}

// recoverWith passes the lease and runs one recovery pass with a ledger
// fault.
func (y *sagaSystem) recoverWith(t *testing.T, f ledgerFault) {
	t.Helper()
	if err := y.passLease(context.Background()); err != nil {
		t.Fatal(err)
	}
	y.ledgerFaults.fault.Store(&f)
	defer y.ledgerFaults.fault.Store(nil)
	if _, err := y.svc.RecoverStale(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// onlyPayment is the id of a customer's one payment, which an unanswered
// request does not tell.
func (y *sagaSystem) onlyPayment(t *testing.T, cid uuid.UUID) string {
	t.Helper()
	var id string
	if err := y.pdb.Super.QueryRow(context.Background(), `SELECT id::text FROM payments.payments WHERE customer_id = $1`, cid).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
