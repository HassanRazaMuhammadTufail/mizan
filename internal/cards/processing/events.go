package processing

import (
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// Event types the cards service publishes (docs/design/events.md). Every
// event of an authorisation has it as its aggregate, so they arrive in
// order.
const (
	aggAuthorisation     = "card_authorisation"
	TypeDecided          = "card_authorisation.decided"
	TypeCaptureSettled   = "card_authorisation.capture_settled"
	TypeRefunded         = "card_authorisation.refunded"
	TypeChargebackPosted = "card_authorisation.chargeback_posted"
)

func authEvent(a sqlcgen.CardsAuthorisation, typ string, payload proto.Message) *outbox.Event {
	return &outbox.Event{AggregateType: aggAuthorisation, AggregateID: a.ID.String(), Type: typ, Payload: payload}
}

// decidedEvent is AuthorisationDecided for a's decision as just recorded.
func decidedEvent(a sqlcgen.CardsAuthorisation, standIn bool) *outbox.Event {
	var exp *timestamppb.Timestamp
	if a.ExpiresAt.Valid {
		exp = timestamppb.New(a.ExpiresAt.Time)
	}
	return authEvent(a, TypeDecided, &eventsv1.AuthorisationDecided{AuthorisationId: a.ID.String(), CardToken: a.Token,
		AccountId: a.AccountID.String(), Approved: a.State == authApproved, ResponseCode: a.ResponseCode, StandIn: standIn,
		AmountMinor: a.AmountMinor, Currency: a.Currency, HoldId: uuidText(a.HoldID), ExpiresAt: exp, Flags: flags(a)})
}

// captureEvent is CaptureSettled for a capture of amount, after a counts it.
func captureEvent(a sqlcgen.CardsAuthorisation, amount int64, steps []Step, fromHold bool) *outbox.Event {
	var txns []string
	for _, s := range steps {
		if s.State == stDone && s.Txn != "" && s.Op != opUndo {
			txns = append(txns, s.Txn)
		}
	}
	return authEvent(a, TypeCaptureSettled, &eventsv1.CaptureSettled{AuthorisationId: a.ID.String(), CardToken: a.Token,
		AccountId: a.AccountID.String(), AmountMinor: amount, Currency: a.Currency, CapturedMinor: a.CapturedMinor,
		FromHold: fromHold, LedgerTransactionIds: txns, Flags: flags(a)})
}

// refundEvent is Refunded for an approved refund of amount.
func refundEvent(a sqlcgen.CardsAuthorisation, amount int64, txn string) *outbox.Event {
	return authEvent(a, TypeRefunded, &eventsv1.Refunded{AuthorisationId: a.ID.String(), CardToken: a.Token,
		AccountId: a.AccountID.String(), AmountMinor: amount, Currency: a.Currency, RefundedMinor: a.RefundedMinor,
		LedgerTransactionId: txn})
}

// chargebackEvent is ChargebackPosted for dispute d as decided.
func chargebackEvent(a sqlcgen.CardsAuthorisation, d sqlcgen.CardsDispute, credited int64, state, txn string) *outbox.Event {
	return authEvent(a, TypeChargebackPosted, &eventsv1.ChargebackPosted{AuthorisationId: a.ID.String(), CardToken: a.Token,
		AccountId: a.AccountID.String(), DisputeId: d.ID.String(), ChargebackId: d.ChargebackID, Reason: d.Reason,
		AmountMinor: d.AmountMinor, CreditedMinor: credited, Currency: d.Currency, State: state, LedgerTransactionId: txn})
}

func flags(a sqlcgen.CardsAuthorisation) []string {
	if len(a.Flags) == 0 {
		return nil
	}
	return append([]string(nil), a.Flags...)
}

func uuidText(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuid.UUID(u.Bytes).String()
}
