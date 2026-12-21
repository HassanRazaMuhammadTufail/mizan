package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/contractevents"
)

// Schema is the ledger's schema, the one its outbox lives in.
const Schema = "ledger"

// Topic is where the ledger's events are published (docs/design/events.md).
const Topic = "ledger.events.v1"

// Event types and aggregates the ledger writes.
const (
	TypeTransactionPosted = "transaction.posted"
	TypeHoldCreated       = "hold.created"
	TypeHoldSettled       = "hold.settled"
	TypeHoldVoided        = "hold.voided"
	TypeBusinessDayClosed = "business_day.closed"

	aggTransaction = "transaction"
	aggHold        = "hold"
	aggBusinessDay = "business_day"
	// businessDayStream is the aggregate id of every BusinessDayClosed: one
	// stream, so days are sequenced.
	businessDayStream = "ledger"
)

// postEvents writes the events of one recorded transaction in its database
// transaction: exactly one ledger event, and a contract event after it when
// the posting is one (contractevents). The transaction's aggregate comes
// first, then the contract's, always in that order.
func postEvents(ctx context.Context, tx pgx.Tx, p PostParams, out Posted) error {
	t := p.Txn
	ref := t.ExternalRef.String
	eff, at := civil(out.EffectiveDate), timestamppb.New(out.PostedAt.Time)
	entries := legsOf(p.Legs)
	var ev outbox.Event
	switch t.Kind {
	case sqlcgen.LedgerTxnKindPosted:
		ev = outbox.Event{AggregateType: aggTransaction, AggregateID: t.ID.String(), Type: TypeTransactionPosted,
			Payload: &eventsv1.TransactionPosted{TransactionId: t.ID.String(), Code: t.Code, EffectiveDate: eff, PostedAt: at,
				InitiatedService: out.InitiatedService, ReversesId: uuidText(t.ReversesID), ExternalRef: ref, Entries: entries}}
	case sqlcgen.LedgerTxnKindPending:
		var exp *timestamppb.Timestamp
		if t.ExpiresAt.Valid {
			exp = timestamppb.New(t.ExpiresAt.Time)
		}
		ev = outbox.Event{AggregateType: aggHold, AggregateID: t.ID.String(), Type: TypeHoldCreated,
			Payload: &eventsv1.HoldCreated{HoldId: t.ID.String(), Code: t.Code, EffectiveDate: eff, PostedAt: at,
				InitiatedService: out.InitiatedService, ExternalRef: ref, ExpiresAt: exp, Entries: entries}}
	case sqlcgen.LedgerTxnKindPostPending:
		hold := uuidText(t.PendingID)
		ev = outbox.Event{AggregateType: aggHold, AggregateID: hold, Type: TypeHoldSettled,
			Payload: &eventsv1.HoldSettled{HoldId: hold, TransactionId: t.ID.String(), Code: t.Code, EffectiveDate: eff,
				PostedAt: at, InitiatedService: out.InitiatedService, ExternalRef: ref, Entries: entries}}
	case sqlcgen.LedgerTxnKindVoidPending:
		hold := uuidText(t.PendingID)
		ev = outbox.Event{AggregateType: aggHold, AggregateID: hold, Type: TypeHoldVoided,
			Payload: &eventsv1.HoldVoided{HoldId: hold, TransactionId: t.ID.String(), Code: t.Code, EffectiveDate: eff,
				PostedAt: at, InitiatedService: out.InitiatedService, ExternalRef: ref,
				Reason: eventsv1.HoldVoidReason_HOLD_VOID_REASON_REQUESTED}}
	default:
		return fmt.Errorf("store: no event for transaction kind %q", t.Kind)
	}
	if err := write(ctx, tx, ev); err != nil {
		return err
	}
	if t.Kind != sqlcgen.LedgerTxnKindPosted {
		return nil
	}
	return contractEvent(ctx, tx, p, out, eff)
}

// contractEvent writes the product contract event a posting stands for, if
// any (docs/design/events.md, "Product").
func contractEvent(ctx context.Context, tx pgx.Tx, p PostParams, out Posted, eff *date.Date) error {
	m := contractevents.Classify(contractevents.Posting{Service: out.InitiatedService, Code: p.Txn.Code,
		IdempotencyKey: p.Txn.IdempotencyKey, ExternalRef: p.Txn.ExternalRef.String})
	if m.Kind == contractevents.None {
		return nil
	}
	var total int64
	var currency string
	for _, l := range p.Legs {
		if l.Side == sqlcgen.LedgerEntrySideDebit {
			total += l.Amount
			currency = l.Currency
		}
	}
	ev := outbox.Event{AggregateType: contractevents.AggregateType, AggregateID: m.ContractID.String()}
	txn := p.Txn.ID.String()
	switch m.Kind {
	case contractevents.Accrual:
		ev.Type = contractevents.TypeAccrualPosted
		ev.Payload = &eventsv1.ProfitAccrualPosted{ContractId: m.ContractID.String(), ProductCode: m.ProductCode, Kind: m.Accrual,
			TransactionId: txn, EffectiveDate: eff, Period: m.Period, AmountMinor: total, Currency: currency}
	case contractevents.Distribution:
		ev.Type = contractevents.TypeDistributed
		ev.Payload = &eventsv1.ProfitDistributed{ContractId: m.ContractID.String(), ProductCode: m.ProductCode,
			TransactionId: txn, EffectiveDate: eff, Period: m.Period, AmountMinor: total, Currency: currency}
	}
	return write(ctx, tx, ev)
}

// businessDayClosed writes BusinessDayClosed for day in tx.
func businessDayClosed(ctx context.Context, tx pgx.Tx, day time.Time) error {
	var svc string
	if err := tx.QueryRow(ctx, `SELECT current_setting('mizan.service', true)`).Scan(&svc); err != nil {
		return err
	}
	return write(ctx, tx, outbox.Event{AggregateType: aggBusinessDay, AggregateID: businessDayStream, Type: TypeBusinessDayClosed,
		Payload: &eventsv1.BusinessDayClosed{BusinessDate: civil(day), ClosedByService: svc}})
}

// ExpireHolds voids up to batch expired holds through ledger.expire_holds
// and writes a HoldVoided (reason expired) for each void it inserted, in
// the same transaction. The hold-expiry job uses it.
func ExpireHolds(ctx context.Context, tx pgx.Tx, batch int) (int, error) {
	var n int
	if err := tx.QueryRow(ctx, `SELECT ledger.expire_holds($1)`, batch).Scan(&n); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, nil
	}
	// The voids this transaction inserted: expire_holds sets no column a
	// caller could use, but created_xid is this transaction's id. Sorted by
	// hold id, the order every writer locks aggregates in.
	rows, err := tx.Query(ctx, `
		SELECT id, code, pending_id, effective_date, posted_at, initiated_service
		FROM ledger.transactions
		WHERE created_xid = pg_current_xact_id() AND kind = 'void_pending' AND code = 'hold_expiry'
		ORDER BY pending_id`)
	if err != nil {
		return 0, err
	}
	type void struct {
		id, hold uuid.UUID
		code     string
		eff      time.Time
		at       pgtype.Timestamptz
		svc      string
	}
	var voids []void
	for rows.Next() {
		var v void
		if err := rows.Scan(&v.id, &v.code, &v.hold, &v.eff, &v.at, &v.svc); err != nil {
			rows.Close()
			return 0, err
		}
		voids = append(voids, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(voids) != n {
		return 0, fmt.Errorf("store: expire_holds voided %d holds but %d voids are visible", n, len(voids))
	}
	for _, v := range voids {
		if err := write(ctx, tx, outbox.Event{AggregateType: aggHold, AggregateID: v.hold.String(), Type: TypeHoldVoided,
			Payload: &eventsv1.HoldVoided{HoldId: v.hold.String(), TransactionId: v.id.String(), Code: v.code,
				EffectiveDate: civil(v.eff), PostedAt: timestamppb.New(v.at.Time), InitiatedService: v.svc,
				Reason: eventsv1.HoldVoidReason_HOLD_VOID_REASON_EXPIRED}}); err != nil {
			return 0, err
		}
	}
	return n, nil
}

func write(ctx context.Context, tx pgx.Tx, ev outbox.Event) error {
	ev.Topic = Topic
	_, err := outbox.Write(ctx, tx, Schema, ev)
	return err
}

func legsOf(legs []Leg) []*eventsv1.LedgerEntry {
	out := make([]*eventsv1.LedgerEntry, 0, len(legs))
	for _, l := range legs {
		side := eventsv1.LedgerEntrySide_LEDGER_ENTRY_SIDE_CREDIT
		if l.Side == sqlcgen.LedgerEntrySideDebit {
			side = eventsv1.LedgerEntrySide_LEDGER_ENTRY_SIDE_DEBIT
		}
		out = append(out, &eventsv1.LedgerEntry{AccountId: l.AccountID.String(), Side: side, AmountMinor: l.Amount, Currency: l.Currency})
	}
	return out
}

func civil(t time.Time) *date.Date {
	y, m, d := t.Date()
	return &date.Date{Year: int32(y), Month: int32(m), Day: int32(d)} //nolint:gosec // calendar fields are small
}

func uuidText(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuid.UUID(u.Bytes).String()
}
