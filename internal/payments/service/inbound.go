package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/sanctions"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Inbound payments and returns (docs/design/payments.md, "Inbound payments
// and returns (P3.6)").
//
// The rail settles an inbound transfer into Mizan's position before it
// delivers the pacs.008, and never delivers it again. So the message is
// stored first (inbound, created; the UETR is unique, so a second delivery
// finds the first record), and only then decided:
//
//	created --debtor screened clear, account resolved--> settled (payment_in: settlement -> customer)
//	created --potential sanctions match-------------------> held    (payment_suspense: settlement -> suspense)
//	created --sanctions match, unknown or closed account,
//	          other currency, account refused by the ledger--> rejected, and a pacs.004 back to the rail
//
// The decision (screening result, customer and account) is recorded before
// the ledger is called, so a retry posts the same thing to the same account
// under the same ledger key. A returned inbound payment is never posted:
// the rail books the return against the same position, so nothing ever
// reached a Mizan account.
//
// A pacs.004 from the rail is the other bank returning one of Mizan's
// settled outbound payments: a return row is created (one per payment, by
// index), posted from the settlement account back to the customer
// (payment_return) and the outbound payment moves to returned.

// InboundResult is what ApplyCreditTransfer did with a pacs.008.
type InboundResult string

// Results of ApplyCreditTransfer.
const (
	// InboundCredited: the customer's account was credited (now or before).
	InboundCredited InboundResult = "credited"
	// InboundHeld: the money is in suspense pending compliance.
	InboundHeld InboundResult = "held"
	// InboundReturned: not credited; a pacs.004 was sent or is due.
	InboundReturned InboundResult = "returned"
	// InboundStored: recorded; the decision or the posting is left to
	// recovery (a dependency did not answer, or crediting is not
	// configured).
	InboundStored InboundResult = "stored"
	// InboundIncident: the UETR is already recorded for a different
	// transfer. Nothing changed.
	InboundIncident InboundResult = "incident"
)

// ReturnResult is what ApplyPaymentReturn did with a pacs.004.
type ReturnResult string

// Results of ApplyPaymentReturn.
const (
	// ReturnApplied: posted back to the customer; the payment is returned.
	ReturnApplied ReturnResult = "applied"
	// ReturnDuplicate: this return was already posted.
	ReturnDuplicate ReturnResult = "duplicate"
	// ReturnStored: recorded; the posting is left to recovery.
	ReturnStored ReturnResult = "stored"
	// ReturnIncident: no settled outbound payment matches; nothing applied.
	ReturnIncident ReturnResult = "incident"
)

// Reason codes on rejected inbound payments, and the ISO 20022 return
// reason sent with the pacs.004 for each.
const (
	reasonSanctionsMatch   = "sanctions_match"   // RR04 regulatory reason
	reasonAccountNotFound  = "account_not_found" // AC01 incorrect account number
	reasonAccountClosed    = "account_closed"    // AC04 closed account number
	reasonAccountNotActive = "account_not_active"
	reasonCurrencyMismatch = "currency_mismatch" // CURR incorrect currency
)

var returnCodes = map[string]string{
	reasonSanctionsMatch:   "RR04",
	reasonAccountNotFound:  "AC01",
	reasonAccountClosed:    "AC04",
	reasonAccountNotActive: "AC06",
	reasonCurrencyMismatch: "CURR",
}

// errInboundInvalid is a pacs.008 payments cannot record: not addressed to
// Mizan, or parties outside the domestic rail. It is answered 400 and left
// to reconciliation (the rail's camt.053 still has it).
var errInboundInvalid = errors.New("payments: inbound pacs.008 cannot be recorded")

// InboundEnabled reports whether inbound payments are credited: the account
// lookup, the sanctions list, the rail and the suspense account are all
// there. Without any one of them they are only stored.
func (s *Service) InboundEnabled() bool {
	return s.accounts != nil && s.sanctions != nil && s.rail != nil && s.railCfg.SuspenseAccountID != uuid.Nil
}

func validDomesticIBAN(v string) bool {
	i, err := iban.Parse(v)
	return err == nil && i.Country() == "AE" && i.Electronic() == v
}

func validPartyText(v string, required bool) bool {
	if v == "" {
		return !required
	}
	return utf8.ValidString(v) && utf8.RuneCountInString(v) <= 140 && strings.IndexFunc(v, unicode.IsControl) < 0
}

func (s *Service) checkInbound(ct iso20022.CreditTransfer) error {
	switch {
	case s.rail == nil || bic8(ct.Creditor.AgentBIC) != bic8(s.railCfg.BIC):
		return fmt.Errorf("%w: not addressed to this bank", errInboundInvalid)
	case !validDomesticIBAN(ct.Creditor.IBAN) || !validDomesticIBAN(ct.Debtor.IBAN):
		return fmt.Errorf("%w: not a UAE IBAN", errInboundInvalid)
	case !bicPattern.MatchString(ct.Debtor.AgentBIC):
		return fmt.Errorf("%w: debtor agent is not a BIC", errInboundInvalid)
	case !validPartyText(ct.Debtor.Name, true) || !validPartyText(ct.RemittanceInfo, false):
		return fmt.Errorf("%w: text the record cannot hold", errInboundInvalid)
	}
	return nil
}

func bic8(b string) string {
	if len(b) < 8 {
		return b
	}
	return strings.ToUpper(b[:8])
}

// ApplyCreditTransfer records an inbound pacs.008 and credits it, holds it
// in suspense or returns it. It returns an error only if the message was
// not recorded (errInboundInvalid, or the database failed): then the
// callback must not be answered 2xx. Once recorded, anything that fails is
// logged and left to recovery, and the result says so.
func (s *Service) ApplyCreditTransfer(ctx context.Context, ct iso20022.CreditTransfer) (InboundResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.callTimeout)
	defer cancel()
	if err := s.checkInbound(ct); err != nil {
		return "", err
	}
	id := db.Identity{Service: "payments", Actor: RailActor}
	pid, err := s.newID()
	if err != nil {
		return "", err
	}
	np := store.NewPayment{
		ID: pid, Kind: store.KindInbound, AmountMinor: ct.Amount.Minor, Currency: ct.Amount.Currency,
		CounterpartyIban:     pgtype.Text{String: ct.Debtor.IBAN, Valid: true},
		CounterpartyName:     pgtype.Text{String: ct.Debtor.Name, Valid: true},
		CounterpartyAgentBic: pgtype.Text{String: ct.Debtor.AgentBIC, Valid: true},
		CreditorIban:         pgtype.Text{String: ct.Creditor.IBAN, Valid: true},
		Uetr:                 pgtype.Text{String: ct.UETR, Valid: true},
		EndToEndID:           pgtype.Text{String: ct.EndToEndID, Valid: true},
	}
	if ct.RemittanceInfo != "" {
		np.RemittanceInfo = pgtype.Text{String: ct.RemittanceInfo, Valid: true}
	}
	p, err := s.store.CreatePayment(ctx, id, np)
	switch {
	case errors.Is(err, store.ErrDuplicateUETR):
		if p, err = s.store.GetPaymentByUETR(ctx, id, ct.UETR); err != nil {
			return "", err
		}
		if !sameInbound(p, ct) {
			s.log.ErrorContext(ctx, "rail incident: inbound pacs.008 not applied", "incident", "inbound_uetr_conflict",
				"payment_id", p.ID.String(), "uetr", ct.UETR, "kind", string(p.Kind), "state", string(p.State))
			return InboundIncident, nil
		}
		s.log.InfoContext(ctx, "inbound payment delivered again", "payment_id", p.ID.String(), "uetr", ct.UETR,
			"state", string(p.State))
	case errors.Is(err, store.ErrInvalid):
		// A CHECK the validation above should have caught; the constraint
		// name says which.
		return "", fmt.Errorf("%w: %s", errInboundInvalid, safeError(err))
	case err != nil:
		return "", err
	default:
		s.log.InfoContext(ctx, "inbound payment recorded", "payment_id", p.ID.String(), "uetr", ct.UETR)
	}
	return s.processInbound(ctx, id, p), nil
}

// sameInbound reports whether a recorded payment is the transfer ct (a
// second delivery), comparing what the rail fingerprints a transfer by.
func sameInbound(p store.Payment, ct iso20022.CreditTransfer) bool {
	return p.Kind == store.KindInbound && p.EndToEndID.String == ct.EndToEndID && p.AmountMinor == ct.Amount.Minor &&
		p.Currency == ct.Amount.Currency && p.CounterpartyIban.String == ct.Debtor.IBAN &&
		p.CreditorIban.String == ct.Creditor.IBAN
}

// processInbound takes a recorded inbound payment as far as it can go now.
// It is what a delivery, a second delivery and recovery all run.
func (s *Service) processInbound(ctx context.Context, id db.Identity, p store.Payment) InboundResult {
	switch p.State {
	case store.StateSettled, store.StateReturned:
		return InboundCredited
	case store.StateHeld:
		return InboundHeld
	case store.StateRejected:
		s.sendInboundReturn(ctx, id, p)
		return InboundReturned
	}
	if !s.InboundEnabled() {
		s.log.WarnContext(ctx, "inbound payment stored; crediting inbound payments is not configured", "payment_id", p.ID.String())
		return InboundStored
	}
	var err error
	if !p.ScreeningStatus.Valid {
		if p, err = s.decideInbound(ctx, id, p); err != nil {
			s.log.WarnContext(ctx, "inbound payment not decided; left to recovery", "payment_id", p.ID.String(),
				"error", safeError(err))
			return InboundStored
		}
	}
	if p.State == store.StateCreated {
		if p, err = s.postInbound(ctx, id, p); err != nil {
			s.log.WarnContext(ctx, "inbound payment not posted; left to recovery", "payment_id", p.ID.String(),
				"error", safeError(err))
			return InboundStored
		}
	}
	switch p.State {
	case store.StateRejected:
		s.sendInboundReturn(ctx, id, p)
		return InboundReturned
	case store.StateHeld:
		return InboundHeld
	case store.StateSettled, store.StateReturned:
		return InboundCredited
	}
	return InboundStored
}

// decideInbound screens the debtor and resolves the creditor account, then
// records the decision, or rejects the payment (with the pacs.004 it owes).
func (s *Service) decideInbound(ctx context.Context, id db.Identity, p store.Payment) (store.Payment, error) {
	res, err := s.sanctions.ScreenName(p.CounterpartyName.String)
	sc := store.Screening{ListVersion: res.ListVersion}
	switch {
	case errors.Is(err, sanctions.ErrUnscreenable):
		// A name the engine cannot compare is not a clear name.
		sc.Status = sqlcgen.PaymentsScreeningStatusPotentialMatch
	case err != nil:
		return p, err
	case res.Outcome == sanctions.Match:
		sc.Status = sqlcgen.PaymentsScreeningStatusConfirmedMatch
	case res.Outcome == sanctions.Potential:
		sc.Status = sqlcgen.PaymentsScreeningStatusPotentialMatch
	default:
		sc.Status = sqlcgen.PaymentsScreeningStatusClear
	}
	if sc.Status == sqlcgen.PaymentsScreeningStatusConfirmedMatch {
		return s.rejectInbound(ctx, id, p, reasonSanctionsMatch, &sc)
	}

	ra, err := s.accounts.ResolveAccount(ctx, id.Actor, p.CreditorIban.String)
	switch {
	case errors.Is(err, ErrAccountNotFound):
		return s.rejectInbound(ctx, id, p, reasonAccountNotFound, &sc)
	case err != nil:
		return p, err
	case ra.CustomerClosed:
		return s.rejectInbound(ctx, id, p, reasonAccountClosed, &sc)
	case ra.Currency != p.Currency:
		return s.rejectInbound(ctx, id, p, reasonCurrencyMismatch, &sc)
	}
	acct, err := s.ledger.GetAccount(ctx, id.Actor, ra.AccountID)
	switch {
	case ledgererr.Reason(err) == ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND):
		return s.rejectInbound(ctx, id, p, reasonAccountNotFound, &sc)
	case err != nil:
		return p, err
	case acct.Class != ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER:
		return s.rejectInbound(ctx, id, p, reasonAccountNotFound, &sc)
	case acct.Status == ledgerv1.AccountStatus_ACCOUNT_STATUS_CLOSED:
		return s.rejectInbound(ctx, id, p, reasonAccountClosed, &sc)
	case acct.Currency != p.Currency:
		return s.rejectInbound(ctx, id, p, reasonCurrencyMismatch, &sc)
	}
	q, err := s.store.RecordInboundDecision(ctx, id, p.ID, store.InboundDecision{
		CustomerID: ra.CustomerID, AccountID: ra.AccountID, Screening: sc})
	if errors.Is(err, store.ErrStaleState) {
		return s.reread(ctx, id, p)
	}
	if err != nil {
		return p, err
	}
	s.log.InfoContext(ctx, "inbound payment decided", "payment_id", p.ID.String(), "screening", string(sc.Status),
		"list_version", sc.ListVersion)
	return q, nil
}

// postInbound makes the posting the recorded decision calls for: into the
// customer's account if the debtor screened clear, into suspense on a
// potential match. A ledger refusal of the customer's account rejects the
// payment (nothing was posted under the key).
func (s *Service) postInbound(ctx context.Context, id db.Identity, p store.Payment) (store.Payment, error) {
	post := ledgerclient.Posting{PaymentID: p.ID, DebitAccountID: s.railCfg.SettlementAccountID,
		AmountMinor: p.AmountMinor, Currency: p.Currency, CounterpartyRef: p.CounterpartyIbanMasked.String}
	t := store.Transition{ID: p.ID, FromState: store.StateCreated}
	suspense := p.ScreeningStatus.PaymentsScreeningStatus == sqlcgen.PaymentsScreeningStatusPotentialMatch
	if suspense {
		post.Code, post.CreditAccountID = ledgerclient.PaymentSuspenseCode, s.railCfg.SuspenseAccountID
	} else {
		post.Code, post.CreditAccountID = ledgerclient.PaymentInCode, p.CreditorAccountID.Bytes
	}
	txnID, err := s.ledger.PostPayment(ctx, id.Actor, post)
	if err != nil {
		if !suspense {
			switch ledgererr.Reason(err) {
			case ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE):
				return s.rejectInbound(ctx, id, p, reasonAccountNotActive, nil)
			case ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND):
				return s.rejectInbound(ctx, id, p, reasonAccountNotFound, nil)
			case ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_CURRENCY_MISMATCH):
				return s.rejectInbound(ctx, id, p, reasonCurrencyMismatch, nil)
			}
		}
		if !transient(err) {
			s.log.ErrorContext(ctx, "ledger refused an inbound posting unexpectedly", "payment_id", p.ID.String(),
				"code", post.Code, "error", safeError(err), "ledger_reason", ledgererr.Reason(err))
		}
		return p, err
	}
	if suspense {
		t.ToState, t.LedgerSuspenseTxnID = store.StateHeld, pgUUID(txnID)
	} else {
		t.ToState, t.LedgerTxnID = store.StateSettled, pgUUID(txnID)
	}
	q, err := s.store.TransitionPayment(ctx, id, t, nil)
	if errors.Is(err, store.ErrStaleState) {
		return s.reread(ctx, id, p)
	}
	if err != nil {
		return p, err
	}
	if suspense {
		s.log.WarnContext(ctx, "inbound payment held in suspense: potential sanctions match, compliance to review",
			"payment_id", p.ID.String(), "ledger_txn_id", txnID.String())
	} else {
		s.log.InfoContext(ctx, "inbound payment credited", "payment_id", p.ID.String(), "ledger_txn_id", txnID.String())
	}
	return q, nil
}

// rejectInbound rejects a created inbound payment and records the pacs.004
// it owes, in one transaction. The caller sends the pacs.004.
func (s *Service) rejectInbound(ctx context.Context, id db.Identity, p store.Payment, reason string, sc *store.Screening) (store.Payment, error) {
	q, _, err := s.store.RejectInbound(ctx, id, p.ID, reason, returnCodes[reason], sc)
	if errors.Is(err, store.ErrStaleState) {
		return s.reread(ctx, id, p)
	}
	if err != nil {
		return p, err
	}
	s.log.InfoContext(ctx, "inbound payment rejected; returning it", "payment_id", p.ID.String(), "uetr", p.Uetr.String,
		"reason", reason, "return_reason", returnCodes[reason])
	return q, nil
}

// sendInboundReturn sends the pacs.004 a rejected inbound payment owes, if
// the rail has not answered it yet, and records the answer. No answer
// leaves it due for recovery; a refusal is an incident.
func (s *Service) sendInboundReturn(ctx context.Context, id db.Identity, p store.Payment) {
	r, err := s.store.GetInboundReturn(ctx, id, p.ID)
	if err != nil {
		s.log.ErrorContext(ctx, "rejected inbound payment has no pacs.004 record", "payment_id", p.ID.String(),
			"error", safeError(err))
		return
	}
	if r.SentAt.Valid || r.RailRefusedStatus.Valid || s.rail == nil {
		return
	}
	body, err := railclient.Pacs004(railclient.Return{PaymentID: p.ID, CreatedAt: p.CreatedAt.Time, UETR: p.Uetr.String,
		EndToEndID: p.EndToEndID.String, Amount: iso20022.Amount{Minor: p.AmountMinor, Currency: p.Currency},
		ReasonCode: r.ReasonCode})
	if err != nil {
		s.log.ErrorContext(ctx, "rail incident: pacs.004 cannot be built", "incident", "return_unbuildable",
			"payment_id", p.ID.String(), "error", err.Error())
		return
	}
	outcome, code, err := s.rail.SubmitReturn(ctx, body)
	switch outcome {
	case railclient.Accepted:
		if _, err := s.store.MarkInboundReturn(ctx, id, p.ID, 0); err != nil && !errors.Is(err, store.ErrStaleState) {
			s.log.WarnContext(ctx, "pacs.004 sent; answer not recorded", "payment_id", p.ID.String(), "error", safeError(err))
			return
		}
		s.log.InfoContext(ctx, "inbound payment returned to the rail", "payment_id", p.ID.String(), "uetr", p.Uetr.String,
			"return_reason", r.ReasonCode)
	case railclient.Refused:
		s.log.ErrorContext(ctx, "rail incident: pacs.004 refused", "incident", "return_refused", "payment_id", p.ID.String(),
			"uetr", p.Uetr.String, "http_status", code)
		if _, err := s.store.MarkInboundReturn(ctx, id, p.ID, int32(code)); err != nil && !errors.Is(err, store.ErrStaleState) { //nolint:gosec // an HTTP status
			s.log.WarnContext(ctx, "pacs.004 refusal not recorded", "payment_id", p.ID.String(), "error", safeError(err))
		}
	default:
		s.log.WarnContext(ctx, "pacs.004 not answered; left to recovery", "payment_id", p.ID.String(), "error", safeError(err))
	}
}

// ApplyPaymentReturn applies a pacs.004 from the rail: the other bank
// returning one of Mizan's settled outbound payments. The money goes back
// to the account it came from, once; anything that does not match a
// settled outbound payment is an incident and changes nothing. As for a
// pacs.008, an error means nothing was recorded.
func (s *Service) ApplyPaymentReturn(ctx context.Context, pr iso20022.PaymentReturn) (ReturnResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.callTimeout)
	defer cancel()
	id := db.Identity{Service: "payments", Actor: RailActor}
	incident := func(kind string, p *store.Payment) (ReturnResult, error) {
		args := []any{"incident", kind, "uetr", pr.OriginalUETR, "return_reason", pr.ReasonCode}
		if p != nil {
			args = append(args, "payment_id", p.ID.String(), "kind", string(p.Kind), "state", string(p.State))
		}
		s.log.ErrorContext(ctx, "rail incident: pacs.004 not applied", args...)
		return ReturnIncident, nil
	}
	orig, err := s.store.GetPaymentByUETR(ctx, id, pr.OriginalUETR)
	if errors.Is(err, store.ErrNotFound) {
		return incident("return_unknown_uetr", nil)
	}
	if err != nil {
		return "", err
	}
	if orig.Kind != store.KindOutbound || orig.EndToEndID.String != pr.OriginalEndToEndID {
		return incident("return_reference_mismatch", &orig)
	}
	if orig.State != store.StateSettled && orig.State != store.StateReturned {
		return incident("return_for_unsettled_payment", &orig)
	}
	ret, err := s.store.GetLiveReturn(ctx, id, orig.ID)
	if errors.Is(err, store.ErrNotFound) {
		if orig.State == store.StateReturned {
			return incident("returned_without_return", &orig)
		}
		rid, idErr := s.newID()
		if idErr != nil {
			return "", idErr
		}
		ret, err = s.store.CreatePayment(ctx, id, store.NewPayment{
			ID: rid, Kind: store.KindReturn, AmountMinor: pr.Amount.Minor, Currency: pr.Amount.Currency,
			CustomerID: orig.CustomerID, CreditorAccountID: orig.DebtorAccountID, OriginalPaymentID: pgUUID(orig.ID),
			ReturnReasonCode: pgtype.Text{String: pr.ReasonCode, Valid: true},
			EndToEndID:       pgtype.Text{String: pr.OriginalEndToEndID, Valid: true},
		})
		switch {
		case errors.Is(err, store.ErrReturnExists):
			ret, err = s.store.GetLiveReturn(ctx, id, orig.ID)
		case errors.Is(err, store.ErrReturnNotAllowed), errors.Is(err, store.ErrInvalid):
			return incident("return_amount_mismatch", &orig)
		case err == nil:
			s.log.InfoContext(ctx, "return of an outbound payment recorded", "payment_id", ret.ID.String(),
				"original_payment_id", orig.ID.String(), "uetr", pr.OriginalUETR, "return_reason", pr.ReasonCode)
		}
	}
	if err != nil {
		return "", err
	}
	if ret.AmountMinor != pr.Amount.Minor || ret.Currency != pr.Amount.Currency {
		return incident("conflicting_return", &orig)
	}
	if ret.State == store.StateSettled {
		return ReturnDuplicate, nil
	}
	if _, err := s.finishReturn(ctx, id, ret, orig); err != nil {
		s.log.WarnContext(ctx, "return not posted; left to recovery", "payment_id", ret.ID.String(), "error", safeError(err))
		return ReturnStored, nil
	}
	return ReturnApplied, nil
}

// finishReturn posts a created return from the settlement account back to
// the customer's account and records it, with the original payment moving
// to returned, in one transaction.
func (s *Service) finishReturn(ctx context.Context, id db.Identity, ret, orig store.Payment) (store.Payment, error) {
	txnID, err := s.ledger.PostPayment(ctx, id.Actor, ledgerclient.Posting{PaymentID: ret.ID,
		Code: ledgerclient.PaymentReturnCode, DebitAccountID: s.railCfg.SettlementAccountID,
		CreditAccountID: ret.CreditorAccountID.Bytes, AmountMinor: ret.AmountMinor, Currency: ret.Currency,
		CounterpartyRef: orig.CounterpartyIbanMasked.String})
	if err != nil {
		if !transient(err) {
			s.log.ErrorContext(ctx, "rail incident: the ledger refused a return's credit", "incident", "return_credit_refused",
				"payment_id", ret.ID.String(), "original_payment_id", orig.ID.String(), "ledger_reason", ledgererr.Reason(err))
		}
		return ret, err
	}
	q, err := s.store.SettleReturn(ctx, id, ret, txnID)
	if errors.Is(err, store.ErrStaleState) {
		return s.reread(ctx, id, ret)
	}
	if err != nil {
		return ret, err
	}
	s.log.InfoContext(ctx, "outbound payment returned; customer credited", "payment_id", ret.ID.String(),
		"original_payment_id", orig.ID.String(), "ledger_txn_id", txnID.String())
	return q, nil
}

// recoverInbound is recovery's step for inbound payments and returns left
// created, and pacs.004 messages the rail has not answered.
func (s *Service) recoverInbound(ctx context.Context, sys db.Identity, p store.Payment) bool {
	ctx, cancel := context.WithTimeout(ctx, s.callTimeout)
	defer cancel()
	switch p.Kind {
	case store.KindInbound:
		return s.processInbound(ctx, sys, p) != InboundStored
	case store.KindReturn:
		orig, err := s.store.GetPayment(ctx, sys, p.OriginalPaymentID.Bytes)
		if err != nil {
			return false
		}
		_, err = s.finishReturn(ctx, sys, p, orig)
		return err == nil
	}
	return false
}

func (s *Service) recoverInboundReturns(ctx context.Context, sys db.Identity) int {
	due, err := s.store.ListDueInboundReturns(ctx, sys, s.staleBefore(), recoveryBatch)
	if err != nil {
		s.log.WarnContext(ctx, "recovery: due pacs.004 not listed", "error", safeError(err))
		return 0
	}
	done := 0
	for _, r := range due {
		p, err := s.store.GetPayment(ctx, sys, r.PaymentID)
		if err != nil {
			continue
		}
		s.sendInboundReturn(ctx, sys, p)
		if q, err := s.store.GetInboundReturn(ctx, sys, r.PaymentID); err == nil && (q.SentAt.Valid || q.RailRefusedStatus.Valid) {
			done++
		}
	}
	return done
}
