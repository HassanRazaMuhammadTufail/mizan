package processing

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

const outcomeEarly = "capture before its authorisation"

// capture handles a 0220. An advice cannot be refused: the merchant has
// been paid through the scheme. Mizan settles the hold when there is one
// and posts the capture anyway when there is not.
func (e *Engine) capture(ctx context.Context, m *iso8583.Message, k msgKey, ak authKey) error {
	a, err := e.st.Q.GetAuthorisationByKey(ctx, ak.params())
	switch err := store.Err(err); {
	case errors.Is(err, store.ErrNotFound):
		p := newMessage(m, ak, uuid.Nil, stAwaiting, nil)
		p.Outcome = pgtype.Text{String: outcomeEarly, Valid: true}
		e.log.Warn("capture before its authorisation; kept until it arrives", "stan", m.STAN, "rrn", m.RRN)
		_, err := e.st.Q.InsertMessage(ctx, p)
		return store.Err(err)
	case err != nil:
		return err
	}
	steps := e.planCapture(a, m.Amount, k)
	p := newMessage(m, ak, a.ID, stPending, steps)
	row, err := e.insertPending(ctx, nil, p)
	if err != nil {
		return err
	}
	return e.runAndFinish(ctx, row, steps)
}

// force plans a capture posted without a hold: from the customer (steps
// first) or, if the ledger refuses that, from suspense (first+1), flagged
// for recovery from the customer. dep/when make the pair conditional.
func (e *Engine) force(a sqlcgen.CardsAuthorisation, k msgKey, first int, amount int64, dep int, when string) []Step {
	cust := Step{Op: opPost, Tag: tagForce, Key: k.ledgerKey(first), Code: ledgerclient.CodeCapture, Debit: a.AccountID.String(),
		Credit: e.cfg.SettlementAccount.String(), Amount: amount, Currency: "AED", Ref: a.ID.String(), Dep: dep, When: when,
		State: stPlanned}
	susp := Step{Op: opPost, Tag: tagSuspense, Key: k.ledgerKey(first + 1), Code: ledgerclient.CodeCapture,
		Debit: e.cfg.SuspenseAccount.String(), Credit: e.cfg.SettlementAccount.String(), Amount: amount, Currency: "AED",
		Ref: a.ID.String(), Dep: first, When: stFailed, State: stPlanned}
	return []Step{cust, susp}
}

// planCapture is the ledger plan for capturing amount against a.
func (e *Engine) planCapture(a sqlcgen.CardsAuthorisation, amount int64, k msgKey) []Step {
	if a.State != authApproved || !a.HoldID.Valid || !e.now().Before(a.ExpiresAt.Time) {
		return e.force(a, k, 1, amount, 0, "")
	}
	hold := uuid.UUID(a.HoldID.Bytes).String()
	open := a.HoldOpenMinor
	if amount <= open {
		steps := []Step{{Op: opSettle, Tag: tagCapture, Key: k.ledgerKey(1), Code: ledgerclient.CodeAuth, Hold: hold,
			Amount: amount, Ref: a.ID.String(), State: stPlanned}}
		if open > amount {
			r := e.holdStep(k, 2, a.AccountID, open-amount, a.ExpiresAt.Time, a.ID, tagRehold)
			r.Dep, r.When = 1, stDone
			steps = append(steps, r)
		}
		// If the hold is gone (the ledger expired it), post it anyway.
		return append(steps, e.force(a, k, len(steps)+1, amount, 1, stFailed)...)
	}
	// More than is held: settle the hold, post the excess.
	steps := []Step{{Op: opSettle, Tag: tagCapture, Key: k.ledgerKey(1), Code: ledgerclient.CodeAuth, Hold: hold,
		Amount: open, Ref: a.ID.String(), State: stPlanned}}
	ex := e.force(a, k, 2, amount-open, 1, stDone)
	for i := range ex {
		ex[i].Tag += "+" + tagExcess
	}
	steps = append(steps, ex...)
	return append(steps, e.force(a, k, 4, amount, 1, stFailed)...)
}

func hasTag(steps []Step, prefix, state string) bool {
	for _, s := range steps {
		if strings.HasPrefix(s.Tag, prefix) && s.State == state {
			return true
		}
	}
	return false
}

func (e *Engine) finishCapture(ctx context.Context, row sqlcgen.CardsMessage, steps []Step) error {
	a, err := e.getAuth(ctx, row.AuthID)
	if err != nil {
		return err
	}
	a.CapturedMinor += row.AmountMinor
	if hasTag(steps, tagForce, stDone) || hasTag(steps, tagSuspense, stDone) {
		addFlag(&a, flagCaptureNoHold)
	}
	if hasTag(steps, tagSuspense, stDone) {
		addFlag(&a, flagCaptureUncovered)
	}
	for _, s := range steps {
		if strings.HasSuffix(s.Tag, tagExcess) && s.State == stDone {
			addFlag(&a, flagOverCapture)
		}
	}
	if findStep(steps, tagRehold, stFailed) {
		addFlag(&a, flagReholdFailed)
	}
	if row.Outcome.String == outcomeEarly {
		addFlag(&a, flagCaptureEarly)
	}
	var outcome string
	fromHold := findStep(steps, tagCapture, stDone) && !hasTag(steps, tagForce, stDone) && !hasTag(steps, tagSuspense, stDone)
	if fromHold {
		outcome = "captured from the hold"
	} else {
		outcome = "captured without a hold"
	}
	if err := e.markDone(ctx, row, steps, row.AmountMinor, "", nil, outcome, &a,
		captureEvent(a, row.AmountMinor, steps, fromHold)); err != nil {
		return err
	}
	e.log.Info("capture", "auth", a.ID.String(), "stan", row.Stan, "rrn", row.Rrn, "amount_minor", row.AmountMinor,
		"outcome", outcome, "flags", a.Flags)
	return nil
}

// reverse handles a 0400: release amount of what is held (all of it, or
// part of it, re-holding the rest).
func (e *Engine) reverse(ctx context.Context, m *iso8583.Message, k msgKey, ak authKey) ([]byte, error) {
	a, err := e.st.Q.GetAuthorisationByKey(ctx, ak.params())
	switch err := store.Err(err); {
	case errors.Is(err, store.ErrNotFound):
		return e.decline(ctx, newMessage(m, ak, uuid.Nil, stPending, nil), iso8583.RespInvalidTxn, "no such authorisation")
	case err != nil:
		return nil, err
	}
	var steps []Step
	var effect int64
	if a.State == authApproved && a.HoldID.Valid && m.Amount > 0 {
		hold := uuid.UUID(a.HoldID.Bytes).String()
		steps = []Step{{Op: opVoid, Tag: tagRelease, Key: k.ledgerKey(1), Code: ledgerclient.CodeAuth, Hold: hold,
			Ref: a.ID.String(), State: stPlanned}}
		effect = a.HoldOpenMinor
		if m.Amount < a.HoldOpenMinor {
			r := e.holdStep(k, 2, a.AccountID, a.HoldOpenMinor-m.Amount, a.ExpiresAt.Time, a.ID, tagRehold)
			r.Dep, r.When = 1, stDone
			steps = append(steps, r)
			effect = m.Amount
		}
	}
	p := newMessage(m, ak, a.ID, stPending, steps)
	p.EffectMinor = effect
	row, err := e.insertPending(ctx, nil, p)
	if err != nil {
		return nil, err
	}
	if err := e.runSteps(ctx, a.ID, steps, e.messageSink(row.ID)); err != nil {
		// Answer 96 now; the release finishes later (it only gives the
		// customer money back, so finishing it is safe).
		resp, aerr := answer(row, iso8583.RespSystemError, "")
		if aerr != nil {
			return nil, aerr
		}
		uerr := store.Err(e.st.Q.UpdateMessage(ctx, sqlcgen.UpdateMessageParams{ID: row.ID, AuthID: row.AuthID,
			EffectMinor: effect, State: stPending, Steps: encodeSteps(steps),
			ResponseCode: pgtype.Text{String: iso8583.RespSystemError, Valid: true}, Response: resp}))
		if uerr != nil {
			return nil, uerr
		}
		return resp, nil
	}
	row.EffectMinor = effect
	if err := e.finishReverse(ctx, row, steps); err != nil {
		return nil, err
	}
	out, err := e.st.Q.GetMessage(ctx, row.ID)
	return out.Response, store.Err(err)
}

func (e *Engine) finishReverse(ctx context.Context, row sqlcgen.CardsMessage, steps []Step) error {
	a, err := e.getAuth(ctx, row.AuthID)
	if err != nil {
		return err
	}
	effect := int64(0)
	if findStep(steps, tagRelease, stDone) {
		effect = row.EffectMinor
	}
	a.ReversedMinor += effect
	code := iso8583.RespApproved
	resp := row.Response
	if resp == nil {
		if resp, err = answer(row, code, ""); err != nil {
			return err
		}
	} else {
		code = row.ResponseCode.String
	}
	if err := e.markDone(ctx, row, steps, effect, code, resp, "released", &a, nil); err != nil {
		return err
	}
	e.log.Info("reversal", "auth", a.ID.String(), "stan", row.Stan, "rrn", row.Rrn, "released_minor", effect)
	return nil
}

// refund handles a 0200 with processing code 200000: credit the customer
// what the merchant returns, up to what was captured and not refunded.
func (e *Engine) refund(ctx context.Context, m *iso8583.Message, k msgKey, ak authKey) ([]byte, error) {
	p := newMessage(m, ak, uuid.Nil, stPending, nil)
	if m.ProcessingCode != "200000" {
		return e.decline(ctx, p, iso8583.RespInvalidTxn, "only refunds (200000) are accepted")
	}
	a, err := e.st.Q.GetAuthorisationByKey(ctx, ak.params())
	switch err := store.Err(err); {
	case errors.Is(err, store.ErrNotFound):
		return e.decline(ctx, p, iso8583.RespInvalidTxn, "no such authorisation")
	case err != nil:
		return nil, err
	}
	p.AuthID = pgtype.UUID{Bytes: a.ID, Valid: true}
	tok, err := e.vault.Lookup(ctx, m.PAN)
	if err != nil || string(tok) != a.Token {
		return e.decline(ctx, p, iso8583.RespInvalidCard, "card does not match the authorisation")
	}
	if m.Currency != "784" || m.Amount <= 0 || m.Amount > a.CapturedMinor-a.RefundedMinor {
		return e.decline(ctx, p, iso8583.RespInvalidAmount, "more than captured and not refunded")
	}
	steps := []Step{{Op: opPost, Tag: tagRefund, Key: k.ledgerKey(1), Code: ledgerclient.CodeRefund,
		Debit: e.cfg.SettlementAccount.String(), Credit: a.AccountID.String(), Amount: m.Amount, Currency: "AED",
		Ref: a.ID.String(), State: stPlanned}}
	p.Steps = encodeSteps(steps)
	row, err := e.insertPending(ctx, nil, p)
	if err != nil {
		return nil, err
	}
	if err := e.runSteps(ctx, a.ID, steps, e.messageSink(row.ID)); err != nil {
		// Undecided: decline with 96 and undo the credit if it happened,
		// so a merchant who refunds again cannot credit twice.
		steps = append(steps, Step{Op: opUndo, Tag: tagUndo, Key: k.ledgerKey(2), Of: 1, Ref: a.ID.String(), State: stPlanned})
		resp, aerr := answer(row, iso8583.RespSystemError, "")
		if aerr != nil {
			return nil, aerr
		}
		uerr := store.Err(e.st.Q.UpdateMessage(ctx, sqlcgen.UpdateMessageParams{ID: row.ID, AuthID: row.AuthID, State: stPending,
			Steps: encodeSteps(steps), ResponseCode: pgtype.Text{String: iso8583.RespSystemError, Valid: true}, Response: resp}))
		if uerr != nil {
			return nil, uerr
		}
		return resp, nil
	}
	if err := e.finishRefund(ctx, row, steps); err != nil {
		return nil, err
	}
	out, err := e.st.Q.GetMessage(ctx, row.ID)
	return out.Response, store.Err(err)
}

func (e *Engine) finishRefund(ctx context.Context, row sqlcgen.CardsMessage, steps []Step) error {
	a, err := e.getAuth(ctx, row.AuthID)
	if err != nil {
		return err
	}
	resp := row.Response
	code := row.ResponseCode.String
	effect := int64(0)
	outcome := "refund undone after a system error"
	var ev *outbox.Event
	if resp == nil {
		code, outcome = iso8583.RespDoNotHonour, "refund refused by the ledger: "+steps[0].Reason
		if steps[0].State == stDone {
			code, outcome, effect = iso8583.RespApproved, "refunded", row.AmountMinor
			a.RefundedMinor += effect
			ev = refundEvent(a, effect, steps[0].Txn)
		}
		if resp, err = answer(row, code, ""); err != nil {
			return err
		}
	}
	if err := e.markDone(ctx, row, steps, effect, code, resp, outcome, &a, ev); err != nil {
		return err
	}
	e.log.Info("refund", "auth", a.ID.String(), "stan", row.Stan, "rrn", row.Rrn, "amount_minor", row.AmountMinor, "response_code", code)
	return nil
}
