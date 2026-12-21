package processing

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
)

// Authorisation states.
const (
	authApproved = "approved"
	authDeclined = "declined"
)

// Flags for operations.
const (
	flagStandIn          = "stand_in"
	flagStandInOver      = "stand_in_over_issuer_decision" // the network approved what Mizan declined
	flagStandInUnfunded  = "stand_in_without_hold"         // and no hold could be placed
	flagCaptureNoHold    = "capture_without_hold"
	flagCaptureUncovered = "capture_unrecovered" // posted from suspense: recover from the customer
	flagOverCapture      = "over_capture"
	flagReholdFailed     = "rehold_failed"
	flagCaptureEarly     = "capture_before_authorisation"
	flagCBAfterRefund    = "chargeback_over_refundable"
	flagUndone           = "answered_system_error"
)

// decision is the result of the card checks for an authorisation.
type decision struct {
	card sqlcgen.CardsCard // zero if the card is not Mizan's
	code string            // "" when every check passed
	why  string
}

// check runs every check an authorisation needs before the ledger: the
// card (by token, never by number), its status and expiry, the amount and
// currency, and the customer's account in the ledger. A system failure is
// a decline with 96.
func (e *Engine) check(ctx context.Context, m *iso8583.Message) decision {
	if m.ProcessingCode != "000000" {
		return decision{code: iso8583.RespInvalidTxn, why: "unsupported processing code"}
	}
	cur, ok := alphaCurrency[m.Currency]
	if !ok || m.Amount <= 0 {
		return decision{code: iso8583.RespInvalidAmount, why: "unsupported currency or amount"}
	}
	tok, err := e.vault.Lookup(ctx, m.PAN)
	switch {
	case errors.Is(err, tokens.ErrNotFound), errors.Is(err, tokens.ErrPAN), errors.Is(err, tokens.ErrBIN):
		return decision{code: iso8583.RespInvalidCard, why: "card not issued by Mizan"}
	case err != nil:
		e.log.Error("card vault lookup failed", "error", err.Error())
		return decision{code: iso8583.RespSystemError, why: "card vault unavailable"}
	}
	card, err := e.st.Q.GetCard(ctx, string(tok))
	switch err := store.Err(err); {
	case errors.Is(err, store.ErrNotFound):
		return decision{code: iso8583.RespInvalidCard, why: "token has no card"}
	case err != nil:
		return decision{code: iso8583.RespSystemError, why: "card lookup failed"}
	}
	d := decision{card: card}
	now := e.now().UTC()
	switch {
	case card.Status == "closed":
		d.code, d.why = iso8583.RespInvalidCard, "card closed"
	case card.Status != "active":
		d.code, d.why = iso8583.RespDoNotHonour, "card blocked"
	case m.Expiry.Reveal() != card.Expiry:
		d.code, d.why = iso8583.RespExpiredCard, "expiry does not match"
	case card.Expiry < now.Format("0601"):
		d.code, d.why = iso8583.RespExpiredCard, "card expired"
	case card.Currency != cur:
		d.code, d.why = iso8583.RespInvalidAmount, "currency is not the card's"
	}
	if d.code != "" {
		return d
	}
	acct, err := e.ledger.GetAccount(ctx, card.AccountID)
	switch {
	case err != nil:
		d.code, d.why = iso8583.RespSystemError, "ledger unavailable"
	case acct.Status != ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE:
		d.code, d.why = iso8583.RespDoNotHonour, "account not active"
	case acct.Class != ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER || acct.CustomerID != card.CustomerID.String():
		d.code, d.why = iso8583.RespDoNotHonour, "account is not the cardholder's"
	case acct.Currency != cur:
		d.code, d.why = iso8583.RespInvalidAmount, "account currency"
	}
	return d
}

// holdStep plans the authorisation's hold.
func (e *Engine) holdStep(k msgKey, n int, account uuid.UUID, amount int64, expires time.Time, authID uuid.UUID, tag string) Step {
	exp := expires.UTC()
	return Step{Op: opHold, Tag: tag, Key: k.ledgerKey(n), Code: ledgerclient.CodeAuth, Debit: account.String(),
		Credit: e.cfg.SettlementAccount.String(), Amount: amount, Currency: "AED", Expires: &exp, Ref: authID.String(),
		State: stPlanned}
}

func declineCode(r string) string {
	switch r {
	case reasonFunds:
		return iso8583.RespInsufficientFunds
	case reasonInactive:
		return iso8583.RespDoNotHonour
	}
	return iso8583.RespDoNotHonour
}

// authorise handles a 0100.
func (e *Engine) authorise(ctx context.Context, m *iso8583.Message, k msgKey, ak authKey) ([]byte, error) {
	p := newMessage(m, ak, uuid.Nil, stPending, nil)
	// A 0120 for this 0100 got here first (the network gave up on the
	// 0100 before Mizan read it): answer with what is recorded.
	if a, err := e.st.Q.GetAuthorisationByKey(ctx, ak.params()); err == nil {
		p.AuthID = pgtype.UUID{Bytes: a.ID, Valid: true}
		resp, err := answer(rowOf(p), a.ResponseCode, a.AuthCode.String)
		if err != nil {
			return nil, err
		}
		return resp, e.doneMessage(ctx, p, a.ResponseCode, resp, "authorisation already decided by stand-in")
	} else if err := store.Err(err); !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	d := e.check(ctx, m)
	if d.code != "" {
		return e.decline(ctx, p, d.code, d.why)
	}
	code, err := newAuthCode()
	if err != nil {
		return nil, err
	}
	authID := uuid.Must(uuid.NewV7())
	expires := e.now().Add(e.cfg.AuthValidity)
	steps := []Step{e.holdStep(k, 1, d.card.AccountID, m.Amount, expires, authID, tagHold)}
	p.AuthID = pgtype.UUID{Bytes: authID, Valid: true}
	p.Steps = encodeSteps(steps)
	auth := sqlcgen.InsertAuthorisationParams{ID: authID, Token: d.card.Token, AccountID: d.card.AccountID,
		AcquirerID: ak.acq, Stan: m.STAN, TransmissionTime: m.TransmissionDateTime, Rrn: m.RRN, MerchantID: m.MerchantID,
		AmountMinor: m.Amount, Currency: "AED", State: authDeclined, ResponseCode: iso8583.RespSystemError,
		AuthCode: pgtype.Text{String: code, Valid: true}, ExpiresAt: pgtype.Timestamptz{Time: expires, Valid: true}, Flags: []string{}}
	row, err := e.insertPending(ctx, &auth, p)
	if err != nil {
		return nil, err
	}
	if err := e.runSteps(ctx, authID, steps, e.messageSink(row.ID)); err != nil {
		// The hold's outcome is unknown and the network will not wait:
		// decline with 96 now, and plan to undo the hold if it turns out to
		// exist. Recovery (or this message's repeat) finishes it.
		steps = append(steps, Step{Op: opUndo, Tag: tagUndo, Key: k.ledgerKey(len(steps) + 1), Of: 1, Ref: authID.String(), State: stPlanned})
		resp, aerr := answer(row, iso8583.RespSystemError, "")
		if aerr != nil {
			return nil, aerr
		}
		uerr := e.st.Tx(ctx, func(q *sqlcgen.Queries) error {
			return q.UpdateMessage(ctx, sqlcgen.UpdateMessageParams{ID: row.ID, AuthID: row.AuthID, State: stPending,
				Steps: encodeSteps(steps), ResponseCode: pgtype.Text{String: iso8583.RespSystemError, Valid: true}, Response: resp,
				Outcome: pgtype.Text{String: "ledger undecided; declined, hold to be undone", Valid: true}})
		})
		if uerr != nil {
			return nil, uerr
		}
		e.log.Error("authorisation declined: ledger undecided", "stan", m.STAN, "rrn", m.RRN, "error", err.Error())
		return resp, nil
	}
	if err := e.finishAuthorise(ctx, row, steps); err != nil {
		return nil, err
	}
	out, err := e.st.Q.GetMessage(ctx, row.ID)
	if err != nil {
		return nil, store.Err(err)
	}
	return out.Response, nil
}

func (e *Engine) finishAuthorise(ctx context.Context, row sqlcgen.CardsMessage, steps []Step) error {
	a, err := e.getAuth(ctx, row.AuthID)
	if err != nil {
		return err
	}
	code := iso8583.RespApproved
	outcome := "approved"
	switch {
	case row.Response != nil: // answered 96 while the hold was undecided
		code, outcome = iso8583.RespSystemError, "declined (system error); hold undone"
		addFlag(&a, flagUndone)
	case steps[0].State == stDone:
	default:
		code, outcome = declineCode(steps[0].Reason), "declined by the ledger: "+steps[0].Reason
	}
	a.ResponseCode = code
	a.State = authDeclined
	if code == iso8583.RespApproved {
		a.State = authApproved
	}
	resp := row.Response
	if resp == nil {
		if resp, err = answer(row, code, a.AuthCode.String); err != nil {
			return err
		}
	}
	if err := e.markDone(ctx, row, steps, 0, code, resp, outcome, &a, decidedEvent(a, false)); err != nil {
		return err
	}
	e.log.Info("authorisation", "auth", a.ID.String(), "token", a.Token, "stan", row.Stan, "rrn", row.Rrn,
		"amount_minor", row.AmountMinor, "response_code", code)
	return e.afterAuth(ctx, a)
}

// standIn handles a 0120: the network decided for Mizan because Mizan did
// not answer the 0100 in time. Mizan makes its books match the decision:
// the network has told the merchant, and captures will follow an approval.
func (e *Engine) standIn(ctx context.Context, m *iso8583.Message, k msgKey, ak authKey) error {
	netOK := m.ResponseCode == iso8583.RespApproved
	p := newMessage(m, ak, uuid.Nil, stPending, nil)
	p.ResponseCode = pgtype.Text{String: m.ResponseCode, Valid: true} // the network's decision
	var steps []Step
	a, err := e.st.Q.GetAuthorisationByKey(ctx, ak.params())
	switch err := store.Err(err); {
	case errors.Is(err, store.ErrNotFound):
		// Mizan never decided this 0100. Decide what it would have.
		d := e.check(ctx, m)
		if d.card.Token == "" {
			e.log.Warn("stand-in advice for a card Mizan cannot find", "stan", m.STAN, "rrn", m.RRN, "network_code", m.ResponseCode)
			return e.doneMessage(ctx, p, m.ResponseCode, nil, "stand-in for a card Mizan cannot find")
		}
		authID := uuid.Must(uuid.NewV7())
		expires := e.now().Add(e.cfg.AuthValidity)
		flags := []string{flagStandIn}
		if netOK && d.code != "" {
			flags = append(flags, flagStandInOver)
		}
		auth := sqlcgen.InsertAuthorisationParams{ID: authID, Token: d.card.Token, AccountID: d.card.AccountID,
			AcquirerID: ak.acq, Stan: m.STAN, TransmissionTime: m.TransmissionDateTime, Rrn: m.RRN, MerchantID: m.MerchantID,
			AmountMinor: m.Amount, Currency: "AED", State: authDeclined, ResponseCode: m.ResponseCode, StandIn: true,
			ExpiresAt: pgtype.Timestamptz{Time: expires, Valid: true}, Flags: flags}
		if netOK {
			auth.AuthCode = pgtype.Text{String: m.AuthCode, Valid: validAuthCode(m.AuthCode)}
			steps = []Step{e.holdStep(k, 1, d.card.AccountID, m.Amount, expires, authID, tagHold)}
		}
		p.AuthID = pgtype.UUID{Bytes: authID, Valid: true}
		p.Steps = encodeSteps(steps)
		row, err := e.insertPending(ctx, &auth, p)
		if err != nil {
			return err
		}
		return e.runAndFinish(ctx, row, steps)
	case err != nil:
		return err
	}
	ourOK := a.State == authApproved
	addFlag(&a, flagStandIn)
	a.StandIn = true
	if netOK {
		a.AuthCode = pgtype.Text{String: m.AuthCode, Valid: validAuthCode(m.AuthCode)}
	}
	switch {
	case ourOK && !netOK && a.HoldID.Valid:
		steps = []Step{{Op: opVoid, Tag: tagRelease, Key: k.ledgerKey(1), Code: ledgerclient.CodeAuth,
			Hold: uuid.UUID(a.HoldID.Bytes).String(), Ref: a.ID.String(), State: stPlanned}}
	case !ourOK && netOK:
		addFlag(&a, flagStandInOver)
		steps = []Step{e.holdStep(k, 1, a.AccountID, a.AmountMinor, a.ExpiresAt.Time, a.ID, tagHold)}
	}
	p.AuthID = pgtype.UUID{Bytes: a.ID, Valid: true}
	p.Steps = encodeSteps(steps)
	var row sqlcgen.CardsMessage
	err = e.st.Tx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.UpdateAuthorisation(ctx, authUpdate(a)); err != nil {
			return err
		}
		var err error
		row, err = q.InsertMessage(ctx, p)
		return err
	})
	if err != nil {
		return err
	}
	return e.runAndFinish(ctx, row, steps)
}

func validAuthCode(s string) bool {
	if len(s) != 6 || s == "000000" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// runAndFinish runs a pending advice's steps and finishes it. An undecided
// step leaves it pending for recovery; the advice is still taken.
func (e *Engine) runAndFinish(ctx context.Context, row sqlcgen.CardsMessage, steps []Step) error {
	var authID uuid.UUID
	if row.AuthID.Valid {
		authID = row.AuthID.Bytes
	}
	if err := e.runSteps(ctx, authID, steps, e.messageSink(row.ID)); err != nil {
		if errors.Is(err, errUndecided) {
			e.log.Error("advice left pending: ledger undecided", "mti", row.Mti, "stan", row.Stan, "rrn", row.Rrn)
			return nil
		}
		return err
	}
	return e.finish(ctx, row, steps)
}

func (e *Engine) finishStandIn(ctx context.Context, row sqlcgen.CardsMessage, steps []Step) error {
	a, err := e.getAuth(ctx, row.AuthID)
	if err != nil {
		return err
	}
	netCode := row.ResponseCode.String
	a.ResponseCode = netCode
	a.State = authDeclined
	if netCode == iso8583.RespApproved {
		a.State = authApproved
		if len(steps) > 0 && steps[0].Op == opHold && steps[0].State == stFailed {
			addFlag(&a, flagStandInUnfunded)
		}
	}
	if err := e.markDone(ctx, row, steps, 0, netCode, nil, "stand-in advice applied", &a, decidedEvent(a, true)); err != nil {
		return err
	}
	e.log.Warn("stand-in advice", "auth", a.ID.String(), "stan", row.Stan, "rrn", row.Rrn, "network_code", netCode, "flags", a.Flags)
	return e.afterAuth(ctx, a)
}

// afterAuth applies captures that arrived before their authorisation
// (capture_before_auth), now that it is decided.
func (e *Engine) afterAuth(ctx context.Context, a sqlcgen.CardsAuthorisation) error {
	ak := authKey{a.AcquirerID, a.Stan, a.TransmissionTime}
	rows, err := e.st.Q.OpenMessagesForAuthKey(ctx, ak.String())
	if err != nil {
		return store.Err(err)
	}
	for _, r := range rows {
		if r.State != stAwaiting {
			continue
		}
		if a, err = e.st.Q.GetAuthorisation(ctx, a.ID); err != nil {
			return store.Err(err)
		}
		k := msgKey{r.Mti, r.AcquirerID, r.Stan, r.Rrn, r.TransmissionTime}
		steps := e.planCapture(a, r.AmountMinor, k)
		r.AuthID = pgtype.UUID{Bytes: a.ID, Valid: true}
		r.Steps = encodeSteps(steps)
		r.State = stPending
		if err := e.st.Q.UpdateMessage(ctx, sqlcgen.UpdateMessageParams{ID: r.ID, AuthID: r.AuthID, State: stPending,
			Steps: r.Steps, Outcome: r.Outcome}); err != nil {
			return store.Err(err)
		}
		e.log.Info("applying a capture that arrived before its authorisation", "stan", r.Stan, "rrn", r.Rrn)
		if err := e.runAndFinish(ctx, r, steps); err != nil {
			return err
		}
	}
	return nil
}
