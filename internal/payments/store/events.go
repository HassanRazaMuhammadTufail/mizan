package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// Topic is where payments' events are published (docs/design/events.md).
const Topic = "payments.events.v1"

// TypePaymentSettled is the one event payments publishes: the contract AML
// reads (proto/mizan/events/v1/payment_events.proto, internal/aml/consumer).
const TypePaymentSettled = "payment.settled"

// aggPayment is the aggregate type of every payments event; the aggregate
// id is the payment id.
const aggPayment = "payment"

// MinCounterpartyKeyLen is the shortest key WithCounterpartyKey accepts.
const MinCounterpartyKeyLen = 32

// ErrNoCounterpartyKey is returned when a payment that names an account at
// another bank settles and the store has no key to make that account's
// reference with (WithCounterpartyKey). The settlement rolls back with it:
// an event is never written without its counterparty, and never with an IBAN.
var ErrNoCounterpartyKey = errors.New("store: no counterparty reference key configured")

// Option configures a Store.
type Option func(*Store) error

// WithCounterpartyKey sets the key of the counterparty reference: an account
// at another bank is named in events by HMAC-SHA256(key, IBAN) in hex, never
// by its IBAN (ADR-007, payment_events.proto). Equal references mean the
// same account only under the same key, so every replica, and every
// restart, must use the same key. At least MinCounterpartyKeyLen bytes.
func WithCounterpartyKey(key []byte) Option {
	return func(s *Store) error {
		if len(key) < MinCounterpartyKeyLen {
			return fmt.Errorf("store: counterparty reference key must be at least %d bytes", MinCounterpartyKeyLen)
		}
		s.refKey = append([]byte(nil), key...)
		return nil
	}
}

// CounterpartyRef is the reference events give the account at another bank
// with iban: HMAC-SHA256(key, iban), hex. Exported for tests and for
// consumers' tooling that must match a known account under the same key.
func CounterpartyRef(key []byte, iban string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(iban))
	return hex.EncodeToString(m.Sum(nil))
}

// afterTransition writes the event of a state change, in its transaction.
// Only a move to settled is published: it is the one change the event
// contract models (PaymentSettled, "money moved"). Every other change is
// in payment_events, the payment's history, and nowhere else.
func (s *Store) afterTransition(ctx context.Context, tx pgx.Tx, q *sqlcgen.Queries, p Payment) error {
	if p.State != StateSettled {
		return nil
	}
	ev, err := s.settledEvent(ctx, q, p)
	if err != nil {
		return err
	}
	_, err = outbox.Write(ctx, tx, Schema, outbox.Event{Topic: Topic, AggregateType: aggPayment,
		AggregateID: p.ID.String(), Type: TypePaymentSettled, Payload: ev})
	return err
}

// settledEvent builds the PaymentSettled of a payment that has just
// settled. Each side is a Mizan account (customer and account ids) or an
// account at another bank (a keyed reference to its IBAN).
func (s *Store) settledEvent(ctx context.Context, q *sqlcgen.Queries, p Payment) (*eventsv1.PaymentSettled, error) {
	ev := &eventsv1.PaymentSettled{PaymentId: p.ID.String(), Channel: eventsv1.PaymentChannel_PAYMENT_CHANNEL_TRANSFER,
		AmountMinor: p.AmountMinor, Currency: p.Currency, SettledAt: timestamppb.New(p.UpdatedAt.Time)}
	own := func(customer, account pgtype.UUID) *eventsv1.PaymentParty {
		return &eventsv1.PaymentParty{CustomerId: idText(customer), AccountId: idText(account)}
	}
	var err error
	switch p.Kind {
	case KindInternal:
		ev.Debtor = own(p.CustomerID, p.DebtorAccountID)
		ev.Creditor = own(p.CreditorCustomerID, p.CreditorAccountID)
	case KindOutbound:
		ev.Debtor = own(p.CustomerID, p.DebtorAccountID)
		if ev.Creditor, err = s.external(p.CounterpartyIban); err != nil {
			return nil, err
		}
		payee, err := q.GetPayee(ctx, p.PayeeID.Bytes)
		if err != nil {
			return nil, fmt.Errorf("store: settled payment's payee: %w", err)
		}
		ev.PayeeId, ev.PayeeCreatedAt = payee.ID.String(), timestamppb.New(payee.CreatedAt.Time)
	case KindInbound:
		ev.Creditor = own(p.CustomerID, p.CreditorAccountID)
		if ev.Debtor, err = s.external(p.CounterpartyIban); err != nil {
			return nil, err
		}
	case KindReturn:
		// The other side is the account of the payment returned: the
		// creditor of a returned outbound payment, the debtor of a
		// returned inbound one. The return row does not copy it.
		orig, err := q.GetPayment(ctx, p.OriginalPaymentID.Bytes)
		if err != nil {
			return nil, fmt.Errorf("store: settled return's original payment: %w", err)
		}
		other, err := s.external(orig.CounterpartyIban)
		if err != nil {
			return nil, err
		}
		if p.CreditorAccountID.Valid {
			ev.Debtor, ev.Creditor = other, own(p.CustomerID, p.CreditorAccountID)
		} else {
			ev.Debtor, ev.Creditor = own(p.CustomerID, p.DebtorAccountID), other
		}
	default:
		return nil, fmt.Errorf("store: settled payment of kind %q", p.Kind)
	}
	return ev, nil
}

// external is the side of a payment that is an account at another bank.
func (s *Store) external(iban pgtype.Text) (*eventsv1.PaymentParty, error) {
	if !iban.Valid || iban.String == "" {
		return nil, errors.New("store: settled payment has no counterparty account")
	}
	if len(s.refKey) == 0 {
		return nil, ErrNoCounterpartyKey
	}
	return &eventsv1.PaymentParty{ExternalRef: CounterpartyRef(s.refKey, iban.String)}, nil
}

func idText(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuid.UUID(u.Bytes).String()
}
