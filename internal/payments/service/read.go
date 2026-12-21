package service

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
)

const (
	defaultPageSize = 50
	maxPageSize     = 200
)

// GetPayment implements paymentsv1.PaymentServiceServer. A customer actor
// sees only payments they made or received; anything else is
// PAYMENT_NOT_FOUND, so a payment's existence is not revealed. A customer
// who only received the payment sees it without the sender's side (see
// forViewer).
func (s *Service) GetPayment(ctx context.Context, req *paymentsv1.GetPaymentRequest) (*paymentsv1.GetPaymentResponse, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	pid, err := parseID("payment_id", req.GetPaymentId())
	if err != nil {
		return nil, err
	}
	// A customer actor is resolved to their customer before anything is
	// read, so an unbound subject or a customers outage reads nothing.
	var own uuid.UUID
	if who.isCustomer() {
		if own, err = s.customerOf(ctx, who); err != nil {
			return nil, err
		}
	} else if who.Service == API {
		return nil, errCustomerMismatch()
	}
	p, err := s.store.GetPayment(ctx, who.Identity, pid)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errPaymentNotFound()
	}
	if err != nil {
		return nil, s.internal(ctx, "get payment", err)
	}
	if who.isCustomer() {
		mine := made(p, own)
		if !mine && p.CreditorAccountID.Valid {
			accounts, err := s.accountsOf(ctx, who, own)
			if err != nil {
				return nil, err
			}
			mine = slices.Contains(accounts, uuid.UUID(p.CreditorAccountID.Bytes))
		}
		if !mine {
			return nil, errPaymentNotFound()
		}
	}
	return &paymentsv1.GetPaymentResponse{Payment: forViewer(who, own, p)}, nil
}

// ListPayments implements paymentsv1.PaymentServiceServer.
func (s *Service) ListPayments(ctx context.Context, req *paymentsv1.ListPaymentsRequest) (*paymentsv1.ListPaymentsResponse, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return nil, err
	}
	if err := s.actFor(ctx, who, cid); err != nil {
		return nil, err
	}
	size := req.GetPageSize()
	switch {
	case size < 0 || size > maxPageSize:
		return nil, invalid("page_size", "must be 0 to 200")
	case size == 0:
		size = defaultPageSize
	}
	after, err := decodePageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	accounts, err := s.accountsOf(ctx, who, cid)
	if err != nil {
		return nil, err
	}
	ps, err := s.store.ListCustomerPayments(ctx, who.Identity, cid, accounts, after, size+1)
	if err != nil {
		return nil, s.internal(ctx, "list payments", err)
	}
	resp := &paymentsv1.ListPaymentsResponse{}
	if len(ps) > int(size) {
		ps = ps[:size]
		last := ps[len(ps)-1]
		resp.NextPageToken = encodePageToken(store.PageCursor{CreatedAt: last.CreatedAt.Time, ID: last.ID})
	}
	for _, p := range ps {
		resp.Payments = append(resp.Payments, forViewer(who, cid, p))
	}
	return resp, nil
}

// made reports whether the customer made the payment (is its debtor).
func made(p store.Payment, customer uuid.UUID) bool {
	return p.CustomerID.Valid && uuid.UUID(p.CustomerID.Bytes) == customer
}

// forViewer is the API form of a payment for this caller. Staff and system
// callers, and the customer who made the payment, see all of it. A customer
// who only received it (an internal transfer into one of their accounts)
// does not see the sender's side (#169): the sender's customer id and
// account, the sender's payee, the hold and void on the sender's account and
// why the sender's payment was rejected. They keep what a recipient needs:
// amount, currency, state, dates, their own account, the reference and the
// ledger transaction.
func forViewer(who Caller, viewer uuid.UUID, p store.Payment) *paymentsv1.Payment {
	out := toPayment(p)
	if !who.isCustomer() || made(p, viewer) {
		return out
	}
	out.CustomerId = ""
	out.DebtorAccountId = ""
	out.PayeeId = ""
	out.LedgerHoldId = ""
	out.LedgerVoidId = ""
	out.RejectReason = ""
	return out
}

// accountsOf returns the customer's ledger account ids, from the customers
// service. An unknown customer has none.
func (s *Service) accountsOf(ctx context.Context, who Caller, cid uuid.UUID) ([]uuid.UUID, error) {
	k, err := s.customers.KycStatus(ctx, who.Actor, cid)
	if customerserr.Reason(err) == customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND) {
		return nil, nil
	}
	if err != nil {
		if transient(err) {
			return nil, errUnavailable("the customers service")
		}
		return nil, s.internal(ctx, "customer accounts", err)
	}
	out := make([]uuid.UUID, 0, len(k.GetAccounts()))
	for _, a := range k.GetAccounts() {
		if u, err := uuid.Parse(a.GetLedgerAccountId()); err == nil {
			out = append(out, u)
		}
	}
	return out, nil
}

// Page tokens are opaque to clients: base64url of "<unix nanos>.<id>", the
// last payment of the previous page.
func encodePageToken(c store.PageCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAt.UnixNano(), 10) + "." + c.ID.String()))
}

func decodePageToken(tok string) (store.PageCursor, error) {
	if tok == "" {
		return store.PageCursor{}, nil
	}
	bad := invalid("page_token", "is not a token from a previous response")
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return store.PageCursor{}, bad
	}
	ns, id, ok := strings.Cut(string(b), ".")
	if !ok {
		return store.PageCursor{}, bad
	}
	n, err := strconv.ParseInt(ns, 10, 64)
	if err != nil {
		return store.PageCursor{}, bad
	}
	u, err := uuid.Parse(id)
	if err != nil || u == uuid.Nil {
		return store.PageCursor{}, bad
	}
	return store.PageCursor{CreatedAt: time.Unix(0, n).UTC(), ID: u}, nil
}

// toPayment is the API form of a payment. Counterparty details are the
// masked columns; internal payments have none.
func toPayment(p store.Payment) *paymentsv1.Payment {
	out := &paymentsv1.Payment{
		Id:                  p.ID.String(),
		Kind:                paymentKind(p.Kind),
		State:               paymentState(p.State),
		AmountMinor:         p.AmountMinor,
		Currency:            p.Currency,
		CustomerId:          uuidString(p.CustomerID),
		DebtorAccountId:     uuidString(p.DebtorAccountID),
		CreditorAccountId:   uuidString(p.CreditorAccountID),
		Reference:           p.RemittanceInfo.String,
		LedgerTransactionId: uuidString(p.LedgerTxnID),
		RejectReason:        p.Reason.String,
		// Counterparty details are the masked columns only.
		PayeeId:                uuidString(p.PayeeID),
		CounterpartyIbanMasked: p.CounterpartyIbanMasked.String,
		CounterpartyNameMasked: p.CounterpartyNameMasked.String,
		CounterpartyAgentBic:   p.CounterpartyAgentBic.String,
		Uetr:                   p.Uetr.String,
		EndToEndId:             p.EndToEndID.String,
		RailStatus:             railStatus(p.RailStatus),
		RailReasonCode:         p.RailReasonCode.String,
		LedgerHoldId:           uuidString(p.LedgerHoldID),
		LedgerVoidId:           uuidString(p.LedgerVoidID),
		// Returns and inbound payments.
		OriginalPaymentId:           uuidString(p.OriginalPaymentID),
		ReturnReasonCode:            p.ReturnReasonCode.String,
		CreditorIbanMasked:          p.CreditorIbanMasked.String,
		LedgerSuspenseTransactionId: uuidString(p.LedgerSuspenseTxnID),
	}
	if p.CreatedAt.Valid {
		out.CreatedAt = timestamppb.New(p.CreatedAt.Time)
	}
	if p.UpdatedAt.Valid {
		out.UpdatedAt = timestamppb.New(p.UpdatedAt.Time)
	}
	return out
}

func uuidString(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuid.UUID(u.Bytes).String()
}

func paymentKind(k store.PaymentKind) paymentsv1.PaymentKind {
	switch k {
	case store.KindInternal:
		return paymentsv1.PaymentKind_PAYMENT_KIND_INTERNAL
	case store.KindOutbound:
		return paymentsv1.PaymentKind_PAYMENT_KIND_OUTBOUND
	case store.KindInbound:
		return paymentsv1.PaymentKind_PAYMENT_KIND_INBOUND
	case store.KindReturn:
		return paymentsv1.PaymentKind_PAYMENT_KIND_RETURN
	}
	return paymentsv1.PaymentKind_PAYMENT_KIND_UNSPECIFIED
}

func paymentState(s store.PaymentState) paymentsv1.PaymentState {
	switch s {
	case store.StateCreated:
		return paymentsv1.PaymentState_PAYMENT_STATE_CREATED
	case store.StateHeld:
		return paymentsv1.PaymentState_PAYMENT_STATE_HELD
	case store.StateSent:
		return paymentsv1.PaymentState_PAYMENT_STATE_SENT
	case store.StateUnknown:
		return paymentsv1.PaymentState_PAYMENT_STATE_UNKNOWN
	case store.StateSettled:
		return paymentsv1.PaymentState_PAYMENT_STATE_SETTLED
	case store.StateRejected:
		return paymentsv1.PaymentState_PAYMENT_STATE_REJECTED
	case store.StateVoided:
		return paymentsv1.PaymentState_PAYMENT_STATE_VOIDED
	case store.StateReturned:
		return paymentsv1.PaymentState_PAYMENT_STATE_RETURNED
	}
	return paymentsv1.PaymentState_PAYMENT_STATE_UNSPECIFIED
}

func railStatus(r sqlcgen.NullPaymentsRailStatus) paymentsv1.RailStatus {
	if !r.Valid {
		return paymentsv1.RailStatus_RAIL_STATUS_UNSPECIFIED
	}
	switch r.PaymentsRailStatus {
	case store.RailACCP:
		return paymentsv1.RailStatus_RAIL_STATUS_ACCP
	case store.RailPDNG:
		return paymentsv1.RailStatus_RAIL_STATUS_PDNG
	case store.RailACSC:
		return paymentsv1.RailStatus_RAIL_STATUS_ACSC
	case store.RailRJCT:
		return paymentsv1.RailStatus_RAIL_STATUS_RJCT
	}
	return paymentsv1.RailStatus_RAIL_STATUS_UNSPECIFIED
}
