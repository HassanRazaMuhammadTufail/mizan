package consumer

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
)

var at = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func settled() *eventsv1.PaymentSettled {
	return &eventsv1.PaymentSettled{PaymentId: "p1", Channel: eventsv1.PaymentChannel_PAYMENT_CHANNEL_TRANSFER,
		AmountMinor: 500000, Currency: "AED", SettledAt: timestamppb.New(at),
		Debtor:   &eventsv1.PaymentParty{CustomerId: "c1", AccountId: "a1"},
		Creditor: &eventsv1.PaymentParty{CustomerId: "c2", AccountId: "a2"},
		PayeeId:  "py1", PayeeCreatedAt: timestamppb.New(at.Add(-time.Hour))}
}

func envelope(t *testing.T, m proto.Message, version uint32) *eventsv1.Envelope {
	t.Helper()
	p, err := anypb.New(m)
	if err != nil {
		t.Fatal(err)
	}
	return &eventsv1.Envelope{EventType: EventPaymentSettled, SchemaVersion: version, Payload: p}
}

func TestInternalTransferHasBothSides(t *testing.T) {
	ms, err := Movements(envelope(t, settled(), 1))
	if err != nil || len(ms) != 2 {
		t.Fatalf("%+v %v", ms, err)
	}
	out, in := ms[0], ms[1]
	if out.ID != "p1:out" || out.Direction != store.Out || out.CustomerID != "c1" || out.AccountRef != "a1" ||
		out.CounterpartyRef != "a2" || out.PayeeID != "py1" || !out.PayeeCreatedAt.Equal(at.Add(-time.Hour)) {
		t.Errorf("out = %+v", out)
	}
	if in.ID != "p1:in" || in.Direction != store.In || in.CustomerID != "c2" || in.CounterpartyRef != "a1" ||
		in.PayeeID != "" || in.AmountMinor != 500000 || in.Currency != "AED" || !in.OccurredAt.Equal(at) {
		t.Errorf("in = %+v", in)
	}
}

func TestExternalSideIsAReference(t *testing.T) {
	p := settled()
	p.Creditor = &eventsv1.PaymentParty{ExternalRef: "ext-9f2c"}
	p.Channel = eventsv1.PaymentChannel_PAYMENT_CHANNEL_PAYROLL
	ms, err := Movements(envelope(t, p, 1))
	if err != nil || len(ms) != 1 || ms[0].CounterpartyRef != "ext-9f2c" || ms[0].Channel != store.ChannelPayroll {
		t.Fatalf("%+v %v", ms, err)
	}
}

func TestRefusals(t *testing.T) {
	for name, mod := range map[string]func(*eventsv1.PaymentSettled){
		"payment id":   func(p *eventsv1.PaymentSettled) { p.PaymentId = "p 1" },
		"amount":       func(p *eventsv1.PaymentSettled) { p.AmountMinor = 0 },
		"currency":     func(p *eventsv1.PaymentSettled) { p.Currency = "aed" },
		"settled_at":   func(p *eventsv1.PaymentSettled) { p.SettledAt = nil },
		"channel":      func(p *eventsv1.PaymentSettled) { p.Channel = 0 },
		"no customer":  func(p *eventsv1.PaymentSettled) { p.Debtor.CustomerId, p.Creditor.CustomerId = "", "" },
		"both refs":    func(p *eventsv1.PaymentSettled) { p.Creditor.ExternalRef = "x" },
		"no account":   func(p *eventsv1.PaymentSettled) { p.Debtor.AccountId = "" },
		"bad ref":      func(p *eventsv1.PaymentSettled) { p.Creditor = &eventsv1.PaymentParty{ExternalRef: "AE07 0000"} },
		"bad payee id": func(p *eventsv1.PaymentSettled) { p.PayeeId = "x/y" },
	} {
		p := settled()
		mod(p)
		if _, err := Movements(envelope(t, p, 1)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Movements(envelope(t, settled(), 2)); err == nil || !strings.Contains(err.Error(), "schema version") {
		t.Errorf("schema version 2: %v", err)
	}
	if _, err := Movements(envelope(t, wrapperspb.String("x"), 1)); err == nil {
		t.Error("a payload of another type was accepted")
	}
}
