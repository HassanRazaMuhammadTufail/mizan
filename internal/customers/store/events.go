package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// Topic is where the customers service's events are published.
const Topic = "customers.events.v1"

// Producer is the service name the outbox records on every event. The
// transaction's identity names the caller (the BFF, a job), who is not the
// producer, so emit swaps it for this while it writes.
const Producer = "customers"

// aggCustomer is the aggregate of every customers event, keyed by customer
// id, so one customer's changes reach a consumer in order.
const aggCustomer = "customer"

// Event types the customers service publishes (docs/design/events.md).
const (
	TypeCustomerCreated      = "customer.created"
	TypeKycVerified          = "kyc.verified"
	TypeKycRejected          = "kyc.rejected"
	TypeKycLapsed            = "kyc.lapsed"
	TypeStatusChanged        = "customer.status_changed"
	TypeScreeningConfirmed   = "screening.match_confirmed"
	TypeScreeningDismissed   = "screening.match_dismissed"
	TypeChangeApproved       = "change.approved"
	reasonKycVerified        = "kyc_verified"
	reasonKycExpired         = "kyc_expired"
	reasonSanctionsMatch     = "sanctions_potential_match"
	reasonSanctionsConfirmed = "sanctions_match_confirmed"
	reasonCaseDismissed      = "sanctions_case_dismissed"
	reasonFreezeLifted       = "sanctions_freeze_lifted"
)

// emit writes one event for customerID to the outbox in tx, the transaction
// of the change it describes: both commit or neither does. Payloads carry ids,
// states and reason codes only (ADR-007).
func emit(ctx context.Context, tx pgx.Tx, customerID uuid.UUID, typ string, payload proto.Message) error {
	// The outbox takes the producer from mizan.service, which is the
	// caller's name here. Set it to ours for the write, then put it back so
	// the audit rows after it still name the caller.
	var caller string
	if err := tx.QueryRow(ctx, `SELECT coalesce(current_setting('mizan.service', true), '')`).Scan(&caller); err != nil {
		return fmt.Errorf("customers store: read caller: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('mizan.service', $1, true)`, Producer); err != nil {
		return fmt.Errorf("customers store: set producer: %w", err)
	}
	if _, err := outbox.Write(ctx, tx, Schema, outbox.Event{
		Topic: Topic, AggregateType: aggCustomer, AggregateID: customerID.String(), Type: typ, Payload: payload,
	}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('mizan.service', $1, true)`, caller); err != nil {
		return fmt.Errorf("customers store: restore caller: %w", err)
	}
	return nil
}

// emitStatus writes customer.status_changed when the status really changed.
func emitStatus(ctx context.Context, tx pgx.Tx, customerID uuid.UUID, from, to, reason string, caseID, kycRecordID uuid.UUID) error {
	if from == to {
		return nil
	}
	ev := &eventsv1.CustomerStatusChanged{CustomerId: customerID.String(), FromStatus: from, ToStatus: to, ReasonCode: reason}
	if caseID != uuid.Nil {
		ev.CaseId = caseID.String()
	}
	if kycRecordID != uuid.Nil {
		ev.KycRecordId = kycRecordID.String()
	}
	return emit(ctx, tx, customerID, TypeStatusChanged, ev)
}

func expiryOrNil(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}
