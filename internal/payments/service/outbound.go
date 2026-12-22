package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// The outbound payment saga (docs/design/payments.md, "Outbound payments").
//
//	created  --approve, CreateHold-->  held  --pacs.008 202-->  sent
//	                                         --no answer------>  unknown
//	                                         --refused-->        voided (refusal recorded, VoidHold)
//	held | sent | unknown  --pacs.002 ACSC-->  settled (SettleHold)
//	held | sent | unknown  --pacs.002 RJCT-->  voided  (VoidHold)
//	sent     --no final status within the lease-->  unknown
//	unknown  --resubmitted, 202-->                  sent
//
// Every step is committed before the next external call, every ledger call
// uses a key derived from the payment id, and every rail submission carries
// the payment's UETR and the same content, so any step can be repeated
// after a crash. The hold has no expiry; from sent or unknown only the
// rail's RJCT releases it, and nothing releases it after ACSC. A decision
// that releases it is recorded before the ledger is asked to: the rail's
// status, or a held payment's refusal (refused_reason), after which the
// payment can only be voided.

// OpCreateOutbound is the idempotency key operation of CreateOutboundPayment.
const OpCreateOutbound = "create_outbound"

// RailActor is the actor recorded for changes the rail's status reports
// make.
const RailActor = "system:rail"

// Reason codes recorded on outbound payments the saga voids.
const (
	reasonRailRejected   = "rail_rejected"   // the rail's pacs.002 RJCT
	reasonRailRefused    = "rail_refused"    // the rail refused the message outright (4xx)
	reasonMessageInvalid = "message_invalid" // the pacs.008 could not be built; never sent
	// The customers service refused the originator (issue #128): the
	// reason is this prefix and its cause, for example
	// originator_customer_frozen or originator_account_not_found. Never sent.
	reasonOriginatorPrefix = "originator_"
)

// originatorCause is the shape of a refusal cause from customers that is
// used in a payment's reason as is.
var originatorCause = regexp.MustCompile(`^[a-z][a-z_]{0,40}$`)

func (c RailConfig) validate() error {
	switch {
	case !bicPattern.MatchString(c.BIC):
		return errors.New("payments service: the rail BIC is not a BIC")
	case c.SettlementAccountID == uuid.Nil:
		return errors.New("payments service: the rail settlement account is required")
	}
	return nil
}

// outboundIn is a validated CreateOutboundPaymentRequest.
type outboundIn struct {
	customerID, debtor, payee uuid.UUID
	amount                    int64
	currency, reference       string
	stepUp                    *stepUpIn
}

func validateOutbound(req *paymentsv1.CreateOutboundPaymentRequest) (outboundIn, error) {
	var in outboundIn
	if err := validKey(req.GetIdempotencyKey()); err != nil {
		return in, err
	}
	var err error
	if in.customerID, err = parseID("customer_id", req.GetCustomerId()); err != nil {
		return in, err
	}
	if in.debtor, err = parseID("debtor_account_id", req.GetDebtorAccountId()); err != nil {
		return in, err
	}
	if in.payee, err = parseID("payee_id", req.GetPayeeId()); err != nil {
		return in, err
	}
	if in.amount = req.GetAmountMinor(); in.amount <= 0 {
		return in, invalid("amount_minor", "must be greater than zero")
	}
	in.currency = req.GetCurrency()
	if len(in.currency) != 3 || strings.IndexFunc(in.currency, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
		return in, invalid("currency", "must be an ISO 4217 code")
	}
	in.reference = req.GetReference()
	// The reference travels in the pacs.008, which carries text unchanged:
	// no surrounding whitespace either.
	if in.reference != "" && (!utf8.ValidString(in.reference) || utf8.RuneCountInString(in.reference) > maxReferenceLen ||
		strings.IndexFunc(in.reference, unicode.IsControl) >= 0 || strings.TrimSpace(in.reference) != in.reference) {
		return in, invalid("reference", "must be at most 140 characters with no control characters or surrounding spaces")
	}
	in.stepUp, err = validateStepUp(req.GetStepUp())
	return in, err
}

func outboundHash(req *paymentsv1.CreateOutboundPaymentRequest) ([]byte, error) {
	c := proto.Clone(req).(*paymentsv1.CreateOutboundPaymentRequest)
	c.IdempotencyKey = ""
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// CreateOutboundPayment implements paymentsv1.PaymentServiceServer.
func (s *Service) CreateOutboundPayment(ctx context.Context, req *paymentsv1.CreateOutboundPaymentRequest) (*paymentsv1.CreateOutboundPaymentResponse, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	in, err := validateOutbound(req)
	if err != nil {
		return nil, err
	}
	if err := s.actFor(ctx, who, in.customerID); err != nil {
		return nil, err
	}
	if s.rail == nil {
		return nil, paymentserr.New(codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_RAIL_NOT_CONFIGURED,
			"outbound payments are not available: no rail is configured")
	}
	hash, err := outboundHash(req)
	if err != nil {
		return nil, s.internal(ctx, "request hash", err)
	}
	pid, err := s.newID()
	if err != nil {
		return nil, s.internal(ctx, "generate id", err)
	}
	uetr, err := iso20022.NewUETR()
	if err != nil {
		return nil, s.internal(ctx, "generate uetr", err)
	}
	ref := store.KeyRef{ClientID: who.ClientID, Key: req.GetIdempotencyKey()}
	// The counterparty is copied from the payee by the database.
	np := store.NewPayment{
		ID: pid, Kind: store.KindOutbound, AmountMinor: in.amount, Currency: in.currency,
		CustomerID: pgUUID(in.customerID), DebtorAccountID: pgUUID(in.debtor), PayeeID: pgUUID(in.payee),
		Uetr:       pgtype.Text{String: uetr, Valid: true},
		EndToEndID: pgtype.Text{String: strings.ReplaceAll(pid.String(), "-", ""), Valid: true},
	}
	if in.reference != "" {
		np.RemittanceInfo = pgtype.Text{String: in.reference, Valid: true}
	}

	claim := store.Claim{KeyRef: ref, Operation: OpCreateOutbound, RequestHash: hash}
	b, err := s.store.Begin(ctx, who.Identity, claim, &np)
	if errors.Is(err, store.ErrPayeeNotUsable) {
		// Not the customer's, deleted, or no such payee: nothing was
		// written, the key included.
		return nil, errPayeeNotFound()
	}
	if err != nil {
		return nil, s.beginError(ctx, err)
	}
	switch b.Outcome {
	case store.Replay:
		return s.replayOutbound(ctx, b.Key)
	case store.InProgress:
		return s.takeOverOutbound(ctx, who, claim, in.stepUp)
	}
	s.log.InfoContext(ctx, "outbound payment accepted", "payment_id", pid.String(), "uetr", uetr, "caller", who.Service)
	return s.runOutbound(ctx, who.Identity, ref, b.Payment, in.stepUp)
}

func errPayeeNotFound() error {
	return paymentserr.New(codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_FOUND, "no such payee")
}

// takeOverOutbound is takeOver for CreateOutboundPayment.
func (s *Service) takeOverOutbound(ctx context.Context, who Caller, claim store.Claim, su *stepUpIn) (*paymentsv1.CreateOutboundPaymentResponse, error) {
	k, err := s.store.Reclaim(ctx, who.Identity, claim.KeyRef, s.staleBefore())
	if errors.Is(err, store.ErrIdempotencyKeyNotInProgress) {
		b, berr := s.store.Begin(ctx, who.Identity, claim, nil)
		if berr != nil {
			return nil, s.beginError(ctx, berr)
		}
		if b.Outcome == store.Replay {
			return s.replayOutbound(ctx, b.Key)
		}
		return nil, errKeyInProgress()
	}
	if err != nil {
		return nil, s.internal(ctx, "reclaim", err)
	}
	if !k.PaymentID.Valid {
		return nil, s.internal(ctx, "reclaim", errors.New("in-progress outbound key has no payment"))
	}
	p, err := s.store.GetPayment(ctx, who.Identity, k.PaymentID.Bytes)
	if err != nil {
		return nil, s.internal(ctx, "read reclaimed payment", err)
	}
	s.log.InfoContext(ctx, "outbound payment taken over", "payment_id", p.ID.String(), "state", string(p.State), "caller", who.Service)
	return s.runOutbound(ctx, who.Identity, claim.KeyRef, p, su)
}

func errKeyInProgress() error {
	return paymentserr.New(codes.Aborted, paymentsv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_IN_PROGRESS,
		"another attempt with this idempotency key is in progress; retry later")
}

func (s *Service) replayOutbound(ctx context.Context, k store.IdempotencyKey) (*paymentsv1.CreateOutboundPaymentResponse, error) {
	var resp paymentsv1.CreateOutboundPaymentResponse
	if err := s.replayInto(ctx, k, &resp); err != nil {
		return nil, err
	}
	resp.Replayed = true
	return &resp, nil
}

// runOutbound drives an outbound payment whose key this call holds as far
// as it can go now, and then completes the key with the payment as it
// stands: past held, the client's request has been carried out, and what
// remains is the rail's to decide. A refusal before the hold rejects the
// payment and fails the key; a dependency that does not answer leaves both
// for a retry or recovery.
func (s *Service) runOutbound(ctx context.Context, id db.Identity, ref store.KeyRef, p store.Payment, su *stepUpIn) (*paymentsv1.CreateOutboundPaymentResponse, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.callTimeout)
	defer cancel()
	var err error
	if p.State == store.StateCreated {
		if p, err = s.holdOutbound(ctx, id, ref, p, su); err != nil {
			return nil, err
		}
	}
	if p.State == store.StateHeld {
		switch {
		case p.RefusedReason.Valid:
			// Refused by an attempt that stopped before it was voided. The
			// hold may be gone, so nobody is asked again: finish the void.
			p, err = s.releaseRefused(ctx, id, p)
		case finalRailStatus(p):
			// A status report was recorded before the send was: finish it.
			p, err = s.finishOnRail(ctx, id, p)
		default:
			if s.crashed("before_send") {
				return nil, errCrash()
			}
			p, err = s.send(ctx, id, p)
		}
		if err != nil {
			return nil, err
		}
	}
	return s.completeOutbound(ctx, id, ref, p)
}

// holdOutbound decides a created outbound payment if it has no approval,
// places the hold, and records it: created -> held. A refusal rejects the
// payment (nothing sent). A refusal after the hold is placed is recorded
// with the hold before the hold is released (decision 69).
func (s *Service) holdOutbound(ctx context.Context, id db.Identity, ref store.KeyRef, p store.Payment, su *stepUpIn) (store.Payment, error) {
	if p.RefusedReason.Valid {
		// Refused after its hold by an attempt that stopped before it was
		// rejected. The hold may be gone, so nobody is asked again: finish.
		return p, s.rejectHeldRefusal(ctx, id, ref, p)
	}
	if _, err := s.store.GetApproval(ctx, id, p.ID); errors.Is(err, store.ErrNotFound) {
		r, err := s.decideOutbound(ctx, id, p, su)
		if err != nil {
			return p, err
		}
		if r != nil {
			return p, s.reject(ctx, id, ref, p, *r)
		}
	} else if err != nil {
		return p, s.internal(ctx, "read approval", err)
	}

	holdID, err := s.ledger.CreateHold(ctx, id.Actor, ledgerclient.Hold{
		PaymentID: p.ID, DebtorAccountID: p.DebtorAccountID.Bytes, SettlementAccountID: s.railCfg.SettlementAccountID,
		AmountMinor: p.AmountMinor, Currency: p.Currency, CounterpartyRef: p.CounterpartyIbanMasked.String,
	})
	if err != nil {
		if r := ledgerRefusal(err); r != nil {
			return p, s.reject(ctx, id, ref, p, *r)
		}
		return p, s.ledgerFailed(ctx, p, "hold", err)
	}
	if s.crashed("after_hold") {
		return p, errCrash()
	}
	held, err := s.store.TransitionPayment(ctx, id, store.Transition{ID: p.ID, FromState: store.StateCreated,
		ToState: store.StateHeld, LedgerHoldID: pgUUID(holdID)}, nil)
	switch {
	case err == nil:
		s.log.InfoContext(ctx, "outbound payment held", "payment_id", p.ID.String(), "ledger_hold_id", holdID.String())
		return held, nil
	case errors.Is(err, store.ErrPayeeNotUsable):
		// The payee was deleted or its screening changed after the check:
		// the database refuses the hold. The refusal is recorded with the
		// hold first, and only then is the hold released (decision 69): a
		// later attempt, even once the payee is clear again, only finishes
		// the rejection and never sends a payment whose hold may be gone.
		return s.refuseAfterHold(ctx, id, ref, p, holdID)
	case errors.Is(err, store.ErrStaleState):
		return s.reread(ctx, id, p)
	}
	return p, s.internal(ctx, "record hold", err)
}

// refuseAfterHold records that a created payment whose hold was placed is
// refused because its payee changed, with the hold, and then releases the
// hold and rejects the payment.
func (s *Service) refuseAfterHold(ctx context.Context, id db.Identity, ref store.KeyRef, p store.Payment, holdID uuid.UUID) (store.Payment, error) {
	r := payeeNotScreened("changed")
	q, err := s.store.RecordHoldRefusal(ctx, id, p.ID, holdID, r.reason)
	if errors.Is(err, store.ErrStaleState) {
		// Another attempt came first: it refused the payment too, or the
		// payee was cleared again and it held the payment, or it finished.
		if q, err = s.reread(ctx, id, p); err != nil {
			return q, err
		}
		if q.State == store.StateCreated && q.RefusedReason.Valid {
			return q, s.rejectHeldRefusal(ctx, id, ref, q)
		}
		return q, nil
	}
	if err != nil {
		return p, s.internal(ctx, "record refusal", err)
	}
	s.log.WarnContext(ctx, "payee changed after the hold; outbound payment refused, releasing the hold", "payment_id", p.ID.String(),
		"ledger_hold_id", holdID.String(), "reason", r.reason)
	if s.crashed("after_refusal") {
		return q, errCrash()
	}
	return q, s.rejectHeldRefusal(ctx, id, ref, q)
}

// rejectHeldRefusal releases the hold of a created payment whose refusal is
// recorded with its hold, and rejects the payment for that reason. Repeating
// it is safe: the release is idempotent by payment.
func (s *Service) rejectHeldRefusal(ctx context.Context, id db.Identity, ref store.KeyRef, p store.Payment) error {
	if _, err := s.ledger.VoidHold(ctx, id.Actor, resolveOf(p, p.LedgerHoldID.Bytes)); err != nil {
		return s.ledgerFailed(ctx, p, "void", err)
	}
	r, ok := refusalAfterHold(p.RefusedReason.String)
	if !ok {
		return s.internal(ctx, "reject refused payment", fmt.Errorf("payment %s: unknown refusal %q", p.ID, p.RefusedReason.String))
	}
	return s.reject(ctx, id, ref, p, r)
}

// refusalAfterHold is the client's answer for a refusal recorded on a
// created payment with its hold. Only a payee that changed after the check
// is refused there.
func refusalAfterHold(reason string) (refusal, bool) {
	r := payeeNotScreened("changed")
	return r, reason == r.reason
}

// decideOutbound runs the internal transfer's debtor checks, checks the
// payee, runs the fraud rules and records the approval within the limits.
func (s *Service) decideOutbound(ctx context.Context, id db.Identity, p store.Payment, su *stepUpIn) (*refusal, error) {
	customerID := uuid.UUID(p.CustomerID.Bytes)
	kyc, err := s.customers.KycStatus(ctx, id.Actor, customerID)
	if err != nil {
		return s.customersError(ctx, p, err)
	}
	if r := checkDebtor(kyc, p); r != nil {
		return r, nil
	}
	payee, err := s.store.GetPayee(ctx, id, p.PayeeID.Bytes)
	if errors.Is(err, store.ErrNotFound) {
		return &refusal{reason: "payee_not_found", code: codes.NotFound,
			api: paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_FOUND, msg: "no such payee"}, nil
	}
	if err != nil {
		return nil, s.internal(ctx, "read payee", err)
	}
	if payee.CustomerID != customerID || payee.DeletedAt.Valid {
		return &refusal{reason: "payee_not_found", code: codes.NotFound,
			api: paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_FOUND, msg: "no such payee"}, nil
	}
	if payee.ScreeningStatus != sqlcgen.PaymentsScreeningStatusClear {
		r := payeeNotScreened(string(payee.ScreeningStatus))
		return &r, nil
	}
	if at := payee.CreatedAt.Time.Add(s.coolOff); s.coolOff > 0 && s.now().Before(at) {
		return &refusal{reason: "payee_cooling_off", code: codes.FailedPrecondition,
			api: paymentsv1.ErrorReason_ERROR_REASON_PAYEE_COOLING_OFF, msg: "the payee was added too recently to be paid",
			md: map[string]string{"available_at": at.UTC().Format(time.RFC3339)}}, nil
	}
	return s.approve(ctx, id, p, &payee, su)
}

func payeeNotScreened(status string) refusal {
	return refusal{reason: "payee_not_screened", code: codes.FailedPrecondition,
		api: paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_SCREENED, msg: "the payee is not screened clear",
		md: map[string]string{"screening": status}}
}

// send submits the pacs.008 of a held payment and records what the rail's
// answer means: sent (202), unknown (no answer; the hold is kept) or, if
// the rail refused the message itself, voided after releasing the hold.
//
// The originator (the customer's name, IBAN and reference) is asked of
// customers first, for this send only: payments never stores it. If
// customers does not answer nothing is sent and the payment stays held for
// a retry or recovery; if it refuses (the account is not the customer's,
// or the customer may no longer send: frozen, suspended, closed, KYC
// lapsed) nothing is sent and the hold is released (voided, reason
// originator_<cause>).
func (s *Service) send(ctx context.Context, id db.Identity, p store.Payment) (store.Payment, error) {
	o, refused, err := s.originatorOf(ctx, id.Actor, p)
	if err != nil {
		return p, s.dependencyError(ctx, p, "the customers service", err)
	}
	if refused != "" {
		s.log.WarnContext(ctx, "originator refused; outbound payment not sent, releasing the hold", "payment_id", p.ID.String(),
			"reason", refused)
		return s.voidRefused(ctx, id, p, refused)
	}
	outcome, reason, err := s.submit(ctx, p, o)
	if s.crashed("after_send") {
		return p, errCrash()
	}
	switch outcome {
	case railclient.Accepted:
		s.log.InfoContext(ctx, "outbound payment sent", "payment_id", p.ID.String(), "uetr", p.Uetr.String)
		return s.move(ctx, id, p, store.StateSent)
	case railclient.Refused:
		s.log.WarnContext(ctx, "rail refused an outbound payment; releasing the hold", "payment_id", p.ID.String(),
			"uetr", p.Uetr.String, "error", safeError(err))
		return s.voidRefused(ctx, id, p, reason)
	}
	s.log.WarnContext(ctx, "rail answer lost; outbound payment unknown, hold kept", "payment_id", p.ID.String(),
		"uetr", p.Uetr.String, "error", safeError(err))
	return s.move(ctx, id, p, store.StateUnknown)
}

// originatorOf asks customers for the payment's originator. A refusal is
// returned as the payment reason to record (originator_<cause>), with no
// error; err is customers not answering or failing, which a retry may cure.
func (s *Service) originatorOf(ctx context.Context, actor string, p store.Payment) (customersclient.Originator, string, error) {
	o, err := s.customers.PaymentOriginator(ctx, actor, p.CustomerID.Bytes, p.DebtorAccountID.Bytes, p.ID)
	if err == nil {
		return o, "", nil
	}
	switch customerserr.Reason(err) {
	case customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND):
		return o, reasonOriginatorPrefix + "customer_not_found", nil
	case customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND):
		return o, reasonOriginatorPrefix + "account_not_found", nil
	case customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_ORIGINATOR_NOT_ALLOWED):
		cause := customerserr.Info(err).GetMetadata()["cause"]
		if !originatorCause.MatchString(cause) {
			cause = "not_allowed"
		}
		return o, reasonOriginatorPrefix + cause, nil
	}
	return o, "", err
}

// submit builds the payment's pacs.008 with the originator and submits it.
// A message that cannot be built never reached the rail: it is Refused,
// and since the message is built from the payment row and the originator,
// which do not change, no retry would differ.
func (s *Service) submit(ctx context.Context, p store.Payment, o customersclient.Originator) (railclient.Outcome, string, error) {
	body, err := railclient.Pacs008(s.transferOf(p, o))
	if err != nil {
		// iso20022 errors name the XML path, never a value.
		return railclient.Refused, reasonMessageInvalid, err
	}
	outcome, err := s.rail.Submit(ctx, body)
	return outcome, reasonRailRefused, err
}

// transferOf is the pacs.008 content of an outbound payment: the debtor is
// the customer (FATF R.16 originator information: name, account and
// customer identification number, scheme CUST issued by Mizan's BIC), and
// Mizan is the debtor agent.
func (s *Service) transferOf(p store.Payment, o customersclient.Originator) railclient.Transfer {
	return railclient.Transfer{
		PaymentID: p.ID, CreatedAt: p.CreatedAt.Time, UETR: p.Uetr.String, EndToEndID: p.EndToEndID.String,
		Amount: iso20022.Amount{Minor: p.AmountMinor, Currency: p.Currency},
		Debtor: railclient.Party{Name: o.FullName, IBAN: o.IBAN, AgentBIC: s.railCfg.BIC,
			ID: iso20022.PersonID{ID: o.CustomerReference, Scheme: "CUST", Issuer: s.railCfg.BIC}},
		Creditor: railclient.Party{Name: p.CounterpartyName.String, IBAN: p.CounterpartyIban.String,
			AgentBIC: p.CounterpartyAgentBic.String},
		Reference: p.RemittanceInfo.String,
	}
}

// voidRefused records that a held payment is refused, and why, and then
// releases its hold and records held -> voided. The refusal comes first: a
// payment whose hold may be gone must never be sent by a later attempt that
// is no longer refused (decision 67). It does not know about an earlier send
// that a crash left unrecorded: that payment is voided although the rail may
// settle it (decision 68, issue #219).
func (s *Service) voidRefused(ctx context.Context, id db.Identity, p store.Payment, reason string) (store.Payment, error) {
	q, err := s.store.RecordRefusal(ctx, id, p.ID, reason)
	if errors.Is(err, store.ErrStaleState) {
		if q, err = s.reread(ctx, id, p); err != nil || q.State != store.StateHeld {
			return q, err
		}
		switch {
		case q.RefusedReason.Valid:
			return s.releaseRefused(ctx, id, q) // another attempt refused it first
		case finalRailStatus(q):
			return s.finishOnRail(ctx, id, q)
		}
		// ACCP or PDNG arrived meanwhile: the rail has the payment after all.
		s.log.WarnContext(ctx, "refusal not recorded: the rail has the outbound payment", "payment_id", p.ID.String(),
			"uetr", p.Uetr.String, "reason", reason)
		return s.move(ctx, id, q, store.StateSent)
	}
	if err != nil {
		return p, s.internal(ctx, "record refusal", err)
	}
	if s.crashed("after_refusal") {
		return p, errCrash()
	}
	return s.releaseRefused(ctx, id, q)
}

// releaseRefused releases the hold of a payment whose refusal is recorded
// and records held -> voided. Repeating it is safe.
func (s *Service) releaseRefused(ctx context.Context, id db.Identity, p store.Payment) (store.Payment, error) {
	reason := p.RefusedReason.String
	voidID, err := s.ledger.VoidHold(ctx, id.Actor, resolveOf(p, p.LedgerHoldID.Bytes))
	if err != nil {
		return p, s.ledgerFailed(ctx, p, "void", err)
	}
	q, err := s.store.TransitionPayment(ctx, id, store.Transition{ID: p.ID, FromState: store.StateHeld,
		ToState: store.StateVoided, LedgerVoidID: pgUUID(voidID), Reason: pgtype.Text{String: reason, Valid: true}}, nil)
	if errors.Is(err, store.ErrStaleState) {
		return s.reread(ctx, id, p)
	}
	if err != nil {
		return p, s.internal(ctx, "record void", err)
	}
	s.log.InfoContext(ctx, "outbound payment voided", "payment_id", p.ID.String(), "reason", reason)
	return q, nil
}

// finishOnRail acts on a final rail status already recorded on a payment
// in held, sent or unknown: ACSC settles the hold into the settlement
// account, RJCT releases it.
//
// Recording the status does not stop a send or a poll that read the
// payment before it from moving it held -> sent or unknown -> sent. If
// that move lands between the status and this transition, the transition
// loses its compare-and-set; the payment is then still open with the final
// status on it, so finish it again from its new state (the ledger call is
// idempotent by payment). Without this the payment stays sent with ACSC
// recorded until recovery.
func (s *Service) finishOnRail(ctx context.Context, id db.Identity, p store.Payment) (store.Payment, error) {
	for attempt := 1; ; attempt++ {
		q, err := s.finishOnRailFrom(ctx, id, p)
		if err != nil || attempt == 5 || !finalRailStatus(q) ||
			(q.State != store.StateHeld && q.State != store.StateSent && q.State != store.StateUnknown) {
			return q, err
		}
		p = q
	}
}

func (s *Service) finishOnRailFrom(ctx context.Context, id db.Identity, p store.Payment) (store.Payment, error) {
	t := store.Transition{ID: p.ID, FromState: p.State}
	switch p.RailStatus.PaymentsRailStatus {
	case store.RailACSC:
		txnID, err := s.ledger.SettleHold(ctx, id.Actor, resolveOf(p, p.LedgerHoldID.Bytes))
		if err != nil {
			if ledgererr.Reason(err) == ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_OPEN) {
				// Cannot happen while holds have no expiry and only RJCT voids:
				// money left at the rail and the hold is gone.
				s.incident(ctx, "acsc_hold_not_open", p, "ACSC")
			}
			return p, s.ledgerFailed(ctx, p, "settle", err)
		}
		t.ToState, t.LedgerTxnID = store.StateSettled, pgUUID(txnID)
	case store.RailRJCT:
		voidID, err := s.ledger.VoidHold(ctx, id.Actor, resolveOf(p, p.LedgerHoldID.Bytes))
		if err != nil {
			return p, s.ledgerFailed(ctx, p, "void", err)
		}
		t.ToState, t.LedgerVoidID = store.StateVoided, pgUUID(voidID)
		t.Reason = pgtype.Text{String: reasonRailRejected, Valid: true}
	default:
		return p, s.internal(ctx, "finish on rail", fmt.Errorf("payment %s has no final rail status", p.ID))
	}
	q, err := s.store.TransitionPayment(ctx, id, t, nil)
	if errors.Is(err, store.ErrStaleState) {
		return s.reread(ctx, id, p)
	}
	if err != nil {
		return p, s.internal(ctx, "record rail outcome", err)
	}
	s.log.InfoContext(ctx, "outbound payment "+string(q.State), "payment_id", p.ID.String(), "uetr", p.Uetr.String,
		"rail_status", string(p.RailStatus.PaymentsRailStatus), "rail_reason", p.RailReasonCode.String)
	return q, nil
}

// move records a state change that needs no reference, compare-and-set.
// If another worker moved the payment first, its state is the answer; if it
// recorded a refusal, the refusal stands and is finished here.
func (s *Service) move(ctx context.Context, id db.Identity, p store.Payment, to store.PaymentState) (store.Payment, error) {
	q, err := s.store.TransitionPayment(ctx, id, store.Transition{ID: p.ID, FromState: p.State, ToState: to}, nil)
	if errors.Is(err, store.ErrRefusalRule) {
		// Two attempts at once, and this one submitted the payment: the rail
		// may have it although it is refused, so someone must look.
		s.incident(ctx, "sent_after_refusal", p, "")
		if q, err = s.reread(ctx, id, p); err != nil || q.State != store.StateHeld {
			return q, err
		}
		return s.releaseRefused(ctx, id, q)
	}
	if errors.Is(err, store.ErrStaleState) {
		return s.reread(ctx, id, p)
	}
	if err != nil {
		return p, s.internal(ctx, "record "+string(to), err)
	}
	return q, nil
}

func (s *Service) reread(ctx context.Context, id db.Identity, p store.Payment) (store.Payment, error) {
	q, err := s.store.GetPayment(ctx, id, p.ID)
	if err != nil {
		return p, s.internal(ctx, "reread payment", err)
	}
	return q, nil
}

// completeOutbound answers the client and stores the answer on the key.
func (s *Service) completeOutbound(ctx context.Context, id db.Identity, ref store.KeyRef, p store.Payment) (*paymentsv1.CreateOutboundPaymentResponse, error) {
	if p.State == store.StateCreated || p.State == store.StateHeld {
		return nil, s.internal(ctx, "complete outbound", fmt.Errorf("payment %s is still %s", p.ID, p.State))
	}
	if p.State == store.StateRejected {
		// Rejected by another attempt that failed the key: its answer.
		if k, err := s.store.KeyForPayment(ctx, id, p.ID); err == nil && k.State != store.KeyInProgress {
			return s.replayOutbound(ctx, k)
		}
		return nil, s.internal(ctx, "complete outbound", fmt.Errorf("payment %s rejected with its key in progress", p.ID))
	}
	resp := &paymentsv1.CreateOutboundPaymentResponse{Payment: toPayment(p)}
	body, err := proto.Marshal(resp)
	if err != nil {
		return nil, s.internal(ctx, "encode response", err)
	}
	if _, err := s.store.Complete(ctx, id, ref, store.Response{Code: 0, Body: body}); err != nil {
		if errors.Is(err, store.ErrIdempotencyKeyNotInProgress) {
			if k, kerr := s.store.KeyForPayment(ctx, id, p.ID); kerr == nil && k.State != store.KeyInProgress {
				return s.replayOutbound(ctx, k)
			}
		}
		return nil, s.internal(ctx, "complete key", err)
	}
	s.log.InfoContext(ctx, "outbound payment answered", "payment_id", p.ID.String(), "state", string(p.State))
	return resp, nil
}

// ledgerFailed is a ledger call that neither succeeded nor refused the
// movement: the payment stays where it is for a retry or recovery.
func (s *Service) ledgerFailed(ctx context.Context, p store.Payment, step string, err error) error {
	if transient(err) {
		s.log.WarnContext(ctx, "ledger did not answer; outbound payment left to retry", "payment_id", p.ID.String(),
			"step", step, "error", safeError(err))
		return errUnavailable("the ledger")
	}
	s.log.ErrorContext(ctx, "ledger refused an outbound step unexpectedly; left to retry", "payment_id", p.ID.String(),
		"step", step, "error", safeError(err), "ledger_reason", ledgererr.Reason(err))
	return errInternal()
}

// incident logs a rail answer the saga refuses to apply because it
// contradicts what is already final. Someone must look: the rail and the
// ledger may disagree.
func (s *Service) incident(ctx context.Context, kind string, p store.Payment, status string) {
	s.log.ErrorContext(ctx, "rail incident: status report not applied", "incident", kind, "payment_id", p.ID.String(),
		"uetr", p.Uetr.String, "state", string(p.State), "rail_status", string(p.RailStatus.PaymentsRailStatus),
		"reported_status", status)
}

func resolveOf(p store.Payment, holdID uuid.UUID) ledgerclient.Resolve {
	return ledgerclient.Resolve{PaymentID: p.ID, HoldID: holdID, CounterpartyRef: p.CounterpartyIbanMasked.String}
}

func finalRailStatus(p store.Payment) bool {
	return p.RailStatus.Valid && (p.RailStatus.PaymentsRailStatus == store.RailACSC || p.RailStatus.PaymentsRailStatus == store.RailRJCT)
}

func (s *Service) crashed(point string) bool { return s.crash != nil && s.crash(point) }

func errCrash() error {
	return paymentserr.New(codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE,
		"injected crash (tests only)")
}
