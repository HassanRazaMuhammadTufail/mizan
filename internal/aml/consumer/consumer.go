// Package consumer is the AML service's inbox handler: it turns each
// payment.settled event (mizan.events.v1.PaymentSettled, schema version 1)
// into one movement per Mizan side and stores them, in the transaction the
// inbox applies the event in (internal/platform/inbox), so a redelivered
// event stores nothing twice. The rules run later, in internal/aml/engine.
//
// Other event types on the topics are applied as no-ops: the inbox still
// records them, which keeps each stream's sequence moving. A payment.settled
// event this handler cannot use (wrong payload, unknown schema version,
// missing ids, an amount that is not positive) is refused permanently and
// dead-lettered by the inbox.
package consumer

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
)

// The contract this handler reads (proto/mizan/events/v1/payment_events.proto).
const (
	EventPaymentSettled = "payment.settled"
	SchemaVersion       = 1
	// DefaultGroup is the consumer group; the broker grants "aml." groups.
	DefaultGroup = "aml.alerts"
	// DefaultTopic is where payments publishes.
	DefaultTopic = "payments.events.v1"
)

var (
	idRE       = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)
)

// Handler returns the inbox handler for group.
func Handler(st *store.Store, group string) inbox.Handler {
	return func(ctx context.Context, tx pgx.Tx, ev inbox.Event) error {
		env := ev.Envelope
		if env.GetEventType() != EventPaymentSettled {
			return nil
		}
		ms, err := Movements(env)
		if err != nil {
			return inbox.Permanent(err)
		}
		_, err = st.InsertMovements(ctx, tx, store.Source{Group: group, EventID: ev.EventID, Topic: ev.Topic,
			Partition: ev.Partition}, ms)
		return err
	}
}

// Movements decodes a payment.settled envelope into its Mizan sides: the
// debtor's 'out' and the creditor's 'in', each only if that side names a
// customer. Errors mean the event can never be used.
func Movements(env *eventsv1.Envelope) ([]store.Movement, error) {
	if v := env.GetSchemaVersion(); v != SchemaVersion {
		return nil, fmt.Errorf("payment.settled schema version %d is not %d", v, SchemaVersion)
	}
	var p eventsv1.PaymentSettled
	if err := env.GetPayload().UnmarshalTo(&p); err != nil {
		return nil, fmt.Errorf("payment.settled payload: %w", err)
	}
	switch {
	case !idRE.MatchString(p.GetPaymentId()):
		return nil, errors.New("payment.settled: payment_id is missing or malformed")
	case p.GetAmountMinor() <= 0:
		return nil, errors.New("payment.settled: amount must be positive")
	case !currencyRE.MatchString(p.GetCurrency()):
		return nil, errors.New("payment.settled: currency is malformed")
	case !p.GetSettledAt().IsValid() || p.GetSettledAt().AsTime().IsZero():
		return nil, errors.New("payment.settled: settled_at is missing")
	case p.GetPayeeId() != "" && !idRE.MatchString(p.GetPayeeId()):
		return nil, errors.New("payment.settled: payee_id is malformed")
	}
	var ch store.Channel
	switch p.GetChannel() {
	case eventsv1.PaymentChannel_PAYMENT_CHANNEL_TRANSFER:
		ch = store.ChannelTransfer
	case eventsv1.PaymentChannel_PAYMENT_CHANNEL_PAYROLL:
		ch = store.ChannelPayroll
	case eventsv1.PaymentChannel_PAYMENT_CHANNEL_CARD:
		ch = store.ChannelCard
	default:
		return nil, fmt.Errorf("payment.settled: channel %v", p.GetChannel())
	}
	debtorRef, err := ref(p.GetDebtor(), "debtor")
	if err != nil {
		return nil, err
	}
	creditorRef, err := ref(p.GetCreditor(), "creditor")
	if err != nil {
		return nil, err
	}
	base := store.Movement{PaymentID: p.GetPaymentId(), Channel: ch, AmountMinor: p.GetAmountMinor(),
		Currency: p.GetCurrency(), OccurredAt: p.GetSettledAt().AsTime()}
	var out []store.Movement
	if d := p.GetDebtor(); d.GetCustomerId() != "" {
		m := base
		m.ID, m.Direction, m.CustomerID, m.AccountRef, m.CounterpartyRef = p.GetPaymentId()+":out", store.Out,
			d.GetCustomerId(), d.GetAccountId(), creditorRef
		m.PayeeID = p.GetPayeeId()
		if p.GetPayeeId() != "" && p.GetPayeeCreatedAt().IsValid() {
			m.PayeeCreatedAt = p.GetPayeeCreatedAt().AsTime()
		}
		out = append(out, m)
	}
	if c := p.GetCreditor(); c.GetCustomerId() != "" {
		m := base
		m.ID, m.Direction, m.CustomerID, m.AccountRef, m.CounterpartyRef = p.GetPaymentId()+":in", store.In,
			c.GetCustomerId(), c.GetAccountId(), debtorRef
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, errors.New("payment.settled: neither side names a Mizan customer")
	}
	return out, nil
}

// ref checks one side and returns how the other side refers to it: its
// account id, or its external reference.
func ref(p *eventsv1.PaymentParty, side string) (string, error) {
	cust, acct, ext := p.GetCustomerId(), p.GetAccountId(), p.GetExternalRef()
	switch {
	case cust != "" && (!idRE.MatchString(cust) || !idRE.MatchString(acct)):
		return "", fmt.Errorf("payment.settled: %s names a customer without a well-formed account", side)
	case acct != "" && ext != "":
		return "", fmt.Errorf("payment.settled: %s has both an account and an external reference", side)
	case acct != "" && !idRE.MatchString(acct), ext != "" && !idRE.MatchString(ext):
		return "", fmt.Errorf("payment.settled: %s reference is malformed", side)
	}
	if acct != "" {
		return acct, nil
	}
	return ext, nil
}
