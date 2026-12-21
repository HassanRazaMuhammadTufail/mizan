package processing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
)

// Step operations.
const (
	opHold   = "hold"   // CreateHold debit -> credit
	opSettle = "settle" // SettleHold Hold for Amount
	opVoid   = "void"   // VoidHold Hold
	opPost   = "post"   // Post debit -> credit
	opUndo   = "undo"   // void (a hold) or reverse (a posting) made by step Of
)

// Step states.
const (
	stPlanned = "planned" // not yet decided; resent under the same key until it is
	stDone    = "done"
	stFailed  = "failed" // the ledger refused it definitively; nothing was written
	stSkipped = "skipped"
)

// Tags say what a step means to the message that planned it.
const (
	tagHold     = "hold"     // the authorisation's hold
	tagRehold   = "rehold"   // a new hold for what a partial capture or reversal left
	tagCapture  = "capture"  // settles the hold
	tagRelease  = "release"  // voids the hold
	tagForce    = "force"    // capture posted from the customer without a hold
	tagSuspense = "suspense" // capture the customer could not cover, posted from suspense
	tagExcess   = "excess"   // the part of a capture above the hold (with tagForce or tagSuspense)
	tagRefund   = "refund"
	tagCredit   = "credit" // chargeback provisional credit
	tagUndo     = "undo"
)

// Step is one ledger call a message plans. The whole list is committed
// before the first call, and each step's outcome before the next call, so a
// retry after a crash resends exactly the requests that were planned and
// not decided, under the same idempotency keys: the ledger answers a
// request it already applied as a replay and writes nothing.
type Step struct {
	Op       string     `json:"op"`
	Tag      string     `json:"tag"`
	Key      string     `json:"key"`
	Code     string     `json:"code"`
	Debit    string     `json:"debit,omitempty"`
	Credit   string     `json:"credit,omitempty"`
	Amount   int64      `json:"amount_minor,omitempty"`
	Currency string     `json:"currency,omitempty"`
	Expires  *time.Time `json:"expires_at,omitempty"`
	Hold     string     `json:"hold,omitempty"` // settle, void: the hold
	Of       int        `json:"of,omitempty"`   // undo: the step (1-based) to undo
	Dep      int        `json:"dep,omitempty"`  // run only if step Dep (1-based) ended When
	When     string     `json:"when,omitempty"`
	Ref      string     `json:"ref"`
	State    string     `json:"state"`
	Txn      string     `json:"txn,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}

func (s Step) is(tag, state string) bool { return s.Tag == tag && s.State == state }

func findStep(steps []Step, tag, state string) bool {
	for _, s := range steps {
		if s.is(tag, state) {
			return true
		}
	}
	return false
}

func encodeSteps(s []Step) []byte {
	if s == nil {
		s = []Step{}
	}
	b, _ := json.Marshal(s) //nolint:errchkjson // plain struct
	return b
}

func decodeSteps(b []byte) ([]Step, error) {
	var s []Step
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("processing: stored steps: %w", err)
	}
	return s, nil
}

// definitive reasons: the ledger refused and wrote nothing, and resending
// the same request would be refused the same way (or, for funds, might not
// be, which the plan handles by never resending a failed step).
var definitive = map[string]bool{
	reason(ledgerv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS):    true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE):    true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_OPEN):         true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_FOUND):        true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_AMOUNT_EXCEEDS_HOLD):   true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND):     true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_CURRENCY_MISMATCH):     true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_NOT_REVERSIBLE):        true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_ALREADY_REVERSED):      true,
	reason(ledgerv1.ErrorReason_ERROR_REASON_TRANSACTION_NOT_FOUND): true,
}

func reason(r ledgerv1.ErrorReason) string { return ledgererr.ReasonName(r) }

var (
	reasonFunds    = reason(ledgerv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS)
	reasonInactive = reason(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE)
	reasonHoldOpen = reason(ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_OPEN)
	reasonHoldGone = reason(ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_FOUND)
)

// errUndecided wraps a ledger failure that leaves a step undecided (the
// ledger was unreachable, or answered something unexpected).
var errUndecided = errors.New("processing: ledger call undecided")

func uid(s string) uuid.UUID { u, _ := uuid.Parse(s); return u }

func (e *Engine) movement(s Step) ledgerclient.Movement {
	m := ledgerclient.Movement{Key: s.Key, Code: s.Code, Debit: uid(s.Debit), Credit: uid(s.Credit),
		AmountMinor: s.Amount, Currency: s.Currency, Target: uid(s.Hold), Ref: s.Ref, Description: description(s)}
	if s.Expires != nil {
		m.ExpiresAt = *s.Expires
	}
	return m
}

// description is the statement line: fixed text per kind, never merchant
// supplied data.
func description(s Step) string {
	switch s.Tag {
	case tagHold, tagRehold, tagCapture, tagRelease, tagForce, tagSuspense:
		return "Card purchase"
	case tagRefund:
		return "Card refund"
	case tagCredit:
		return "Card chargeback credit (provisional)"
	}
	return "Card adjustment"
}

func (e *Engine) call(ctx context.Context, s Step) (uuid.UUID, error) {
	m := e.movement(s)
	switch s.Op {
	case opHold:
		return e.ledger.CreateHold(ctx, m)
	case opSettle:
		return e.ledger.SettleHold(ctx, m)
	case opVoid:
		return e.ledger.VoidHold(ctx, m)
	case opPost:
		return e.ledger.Post(ctx, m)
	}
	return uuid.Nil, fmt.Errorf("processing: unknown step op %q", s.Op)
}

// stepSink persists a step list and, in the same transaction, the effect
// of step i on the authorisation's hold.
type stepSink func(ctx context.Context, q *sqlcgen.Queries, steps []Step) error

// runSteps executes every planned step in order. It returns errUndecided
// (wrapped) if a call's outcome is unknown; the step stays planned.
func (e *Engine) runSteps(ctx context.Context, authID uuid.UUID, steps []Step, save stepSink) error {
	for i := range steps {
		s := &steps[i]
		if s.State != stPlanned {
			continue
		}
		if s.Dep > 0 {
			if d := steps[s.Dep-1]; d.State != s.When {
				s.State = stSkipped
				if err := e.commitStep(ctx, authID, steps, i, save); err != nil {
					return err
				}
				continue
			}
		}
		if s.Op == opUndo {
			if err := e.undo(ctx, authID, steps, i, save); err != nil {
				return err
			}
			continue
		}
		id, err := e.call(ctx, *s)
		if err := e.decide(s, id, err); err != nil {
			return err
		}
		if err := e.commitStep(ctx, authID, steps, i, save); err != nil {
			return err
		}
	}
	return nil
}

// decide records a call's outcome in s, or returns errUndecided.
func (e *Engine) decide(s *Step, id uuid.UUID, err error) error {
	if err == nil {
		s.State, s.Txn = stDone, id.String()
		return nil
	}
	if r := ledgererr.Reason(err); definitive[r] {
		s.State, s.Reason = stFailed, r
		return nil
	}
	e.log.Warn("ledger call undecided; will be resent", "key", s.Key, "op", s.Op, "reason", ledgererr.Reason(err))
	return fmt.Errorf("%w: %s %s", errUndecided, s.Op, ledgererr.Reason(err))
}

// undo resends the target step if it is still undecided (to learn whether
// it happened and its id), then voids the hold or reverses the posting.
func (e *Engine) undo(ctx context.Context, authID uuid.UUID, steps []Step, i int, save stepSink) error {
	s := &steps[i]
	t := &steps[s.Of-1]
	if t.State == stPlanned {
		id, err := e.call(ctx, *t)
		if err := e.decide(t, id, err); err != nil {
			return err
		}
		if err := e.commitStep(ctx, authID, steps, s.Of-1, save); err != nil {
			return err
		}
	}
	if t.State != stDone {
		s.State = stSkipped
		return e.commitStep(ctx, authID, steps, i, save)
	}
	m := ledgerclient.Movement{Key: s.Key, Code: t.Code, Target: uid(t.Txn), Ref: s.Ref, Description: "Card purchase cancelled"}
	var id uuid.UUID
	var err error
	if t.Op == opHold {
		id, err = e.ledger.VoidHold(ctx, m)
	} else {
		id, err = e.ledger.Reverse(ctx, m)
	}
	if err := e.decide(s, id, err); err != nil {
		return err
	}
	return e.commitStep(ctx, authID, steps, i, save)
}

// commitStep saves the list and applies step i's effect on the hold.
func (e *Engine) commitStep(ctx context.Context, authID uuid.UUID, steps []Step, i int, save stepSink) error {
	return e.st.Tx(ctx, func(q *sqlcgen.Queries) error {
		if err := save(ctx, q, steps); err != nil {
			return err
		}
		if authID == uuid.Nil {
			return nil
		}
		s := steps[i]
		switch {
		case s.Op == opHold && s.State == stDone:
			return q.SetAuthorisationHold(ctx, sqlcgen.SetAuthorisationHoldParams{
				ID: authID, HoldID: pgtype.UUID{Bytes: uid(s.Txn), Valid: true}, HoldOpenMinor: s.Amount})
		case (s.Op == opSettle || s.Op == opVoid) && (s.State == stDone || s.Reason == reasonHoldOpen || s.Reason == reasonHoldGone),
			s.Op == opUndo && s.State == stDone && steps[s.Of-1].Op == opHold:
			return q.SetAuthorisationHold(ctx, sqlcgen.SetAuthorisationHoldParams{ID: authID})
		}
		return nil
	})
}
