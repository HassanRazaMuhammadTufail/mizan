package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

const paymentsTopic = "payments.events.v1"

// publishSettled publishes the payment.settled event of each payment to
// payments.events.v1 as the "payments" certificate, as the payments
// service's outbox publisher would (it has none yet: PR #182).
func publishSettled(ctx context.Context, pays []*paymentsv1.Payment, parties map[string]*customer) error {
	recs := make([]*kgo.Record, 0, len(pays))
	for _, p := range pays {
		r, err := settledEvent(p, parties)
		if err != nil {
			return err
		}
		recs = append(recs, r)
	}
	step("kafka (as payments): %d payment.settled events -> %s", len(recs), paymentsTopic)
	tcfg, err := mtls.ClientConfig(certs("payments"), "kafka")
	if err != nil {
		return err
	}
	tcfg.MinVersion = tls.VersionTLS13
	kc, err := kgo.NewClient(kgo.SeedBrokers("kafka:9092"), kgo.DialTLSConfig(tcfg),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
	if err != nil {
		return err
	}
	defer kc.Close()
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res := kc.ProduceSync(pctx, recs...)
	if err := res.FirstErr(); err != nil {
		return fmt.Errorf("produce: %w", err)
	}
	for _, r := range res {
		outf("partition %d offset %d key %s\n", r.Record.Partition, r.Record.Offset, r.Record.Key)
	}
	return nil
}

// alertLister lists the structuring alerts on one customer, as some member
// of staff would see them.
type alertLister func(ctx context.Context, customerID string) ([]*amlv1.Alert, error)

// staffAPIAlerts reads alerts from the AML service as the staff API does
// (its certificate, a person as the actor), without Kong or a token.
func staffAPIAlerts(ctx context.Context, customerID string) ([]*amlv1.Alert, error) {
	conn, err := dial("staffapi", "aml:9090", "aml")
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	r, err := amlv1.NewAmlServiceClient(conn).ListAlerts(actor(ctx, "x-mizan-actor", "user:smoke-analyst"),
		&amlv1.ListAlertsRequest{Rule: "structuring", CustomerId: customerID, PageSize: 10})
	if err != nil {
		return nil, fmt.Errorf("ListAlerts: %w", err)
	}
	return r.GetAlerts(), nil
}

// amlAlert waits for the AML service to raise a structuring alert on
// target, read through list (who names the reader), and checks that every
// structuring transfer in pays is in its evidence.
func amlAlert(ctx context.Context, list alertLister, who string, pays []*paymentsv1.Payment, target *customer) error {
	step("aml.ListAlerts (%s): a structuring alert on %s (%s)", who, target.name, target.id)
	var alert *amlv1.Alert
	err := poll(ctx, 45*time.Second, time.Second, func() (bool, string, error) {
		alerts, err := list(ctx, target.id)
		if err != nil {
			return false, "", err
		}
		if len(alerts) > 0 {
			alert = alerts[0]
		}
		return alert != nil, "no structuring alert yet", nil
	})
	if err != nil {
		return err
	}
	outf("alert %s rule=%s status=%s customer=%s window %s .. %s evidence=%d\nreason: %s\n", alert.GetAlertId(),
		alert.GetRule(), alert.GetStatus(), alert.GetCustomerId(), alert.GetWindowStart().AsTime().UTC().Format(time.RFC3339),
		alert.GetWindowEnd().AsTime().UTC().Format(time.RFC3339), len(alert.GetEvidenceEventIds()), alert.GetReason())
	// Every structuring transfer must be in the evidence (movement ids are
	// <payment id>:in), unless the evidence was cut short.
	if !alert.GetEvidenceTruncated() {
		have := strings.Join(alert.GetEvidenceEventIds(), " ")
		for _, p := range pays {
			if p.GetAmountMinor() == structMinor && !strings.Contains(have, p.GetId()+":in") {
				return fmt.Errorf("alert %s: payment %s is not in its evidence", alert.GetAlertId(), p.GetId())
			}
		}
	}
	return nil
}

// settledEvent is the payment.settled event payments would write to its
// outbox for p (proto/mizan/events/v1/payment_events.proto), and the Kafka
// record the outbox publisher would send for it: the envelope as value, the
// payment id as key, the ids as headers. Mizan's sides carry customer and
// account ids; the other bank's side an opaque reference, never an IBAN.
func settledEvent(p *paymentsv1.Payment, parties map[string]*customer) (*kgo.Record, error) {
	ev := &eventsv1.PaymentSettled{PaymentId: p.GetId(), Channel: eventsv1.PaymentChannel_PAYMENT_CHANNEL_TRANSFER,
		AmountMinor: p.GetAmountMinor(), Currency: p.GetCurrency(), SettledAt: p.GetUpdatedAt()}
	side := func(account string) *eventsv1.PaymentParty {
		if cu, ok := parties[account]; ok {
			return &eventsv1.PaymentParty{CustomerId: cu.id, AccountId: account}
		}
		return nil
	}
	ev.Debtor = side(p.GetDebtorAccountId())
	if ev.Debtor == nil {
		return nil, fmt.Errorf("payment %s: debtor account is not one of this run's customers", p.GetId())
	}
	if p.GetKind() == paymentsv1.PaymentKind_PAYMENT_KIND_OUTBOUND {
		h := sha256.Sum256([]byte("smoke|" + p.GetPayeeId()))
		ev.Creditor = &eventsv1.PaymentParty{ExternalRef: "ext-" + hex.EncodeToString(h[:8])}
		ev.PayeeId = p.GetPayeeId()
	} else if ev.Creditor = side(p.GetCreditorAccountId()); ev.Creditor == nil {
		return nil, fmt.Errorf("payment %s: creditor account is not one of this run's customers", p.GetId())
	}
	payload, err := anypb.New(ev)
	if err != nil {
		return nil, err
	}
	env := &eventsv1.Envelope{EventId: uuid.Must(uuid.NewV7()).String(), AggregateType: "payment", AggregateId: p.GetId(),
		Sequence: 1, EventType: "payment.settled", OccurredAt: p.GetUpdatedAt(), Producer: "payments", SchemaVersion: 1,
		Payload: payload}
	v, err := proto.Marshal(env)
	if err != nil {
		return nil, err
	}
	return &kgo.Record{Topic: paymentsTopic, Key: []byte(p.GetId()), Value: v, Headers: []kgo.RecordHeader{
		{Key: "content-type", Value: []byte(outbox.ContentType)},
		{Key: "event-id", Value: []byte(env.GetEventId())},
		{Key: "event-type", Value: []byte(env.GetEventType())},
		{Key: "aggregate-type", Value: []byte(env.GetAggregateType())},
		{Key: "sequence", Value: []byte(strconv.FormatUint(env.GetSequence(), 10))},
	}}, nil
}
