package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/sanctions"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
)

// Payees (docs/design/payments.md, "Payees (P3.7)"). A payee is screened
// when it is added, in memory, and the key, the payee, its screening and
// the answer are written in one transaction (store.AddPayeeOnce): there is
// no external call, so nothing is ever left half-done. A potential match is
// saved but cannot be paid until compliance clears it; a match is saved,
// deleted at once and refused, without saying why (no tipping off).

// OpAddPayee is the idempotency key operation of AddPayee.
const OpAddPayee = "add_payee"

const maxPayeeNameLen = 140

type payeeIn struct {
	customerID uuid.UUID
	iban       string // electronic form
	name       string
	bic        string
}

func validatePayee(req *paymentsv1.AddPayeeRequest) (payeeIn, error) {
	var in payeeIn
	if err := validKey(req.GetIdempotencyKey()); err != nil {
		return in, err
	}
	var err error
	if in.customerID, err = parseID("customer_id", req.GetCustomerId()); err != nil {
		return in, err
	}
	i, err := iban.Parse(req.GetIban())
	switch {
	case err != nil:
		return in, invalid("iban", "is not a valid IBAN")
	case i.Country() != "AE":
		return in, invalid("iban", "must be a UAE IBAN: the rail is domestic")
	case i.BankCode() == iban.MizanBankCode:
		return in, invalid("iban", "is a Mizan account; pay it with an internal transfer")
	}
	in.iban = i.Electronic()
	// One space between words, none around them: the form stored and sent.
	in.name = strings.Join(strings.Fields(req.GetName()), " ")
	if in.name == "" || !utf8.ValidString(in.name) || utf8.RuneCountInString(in.name) > maxPayeeNameLen ||
		strings.IndexFunc(in.name, unicode.IsControl) >= 0 {
		return in, invalid("name", "must be 1 to 140 characters with no control characters")
	}
	in.bic = req.GetAgentBic()
	if !bicPattern.MatchString(in.bic) {
		return in, invalid("agent_bic", "must be an 8 or 11 character BIC")
	}
	return in, nil
}

func payeeHash(req *paymentsv1.AddPayeeRequest) ([]byte, error) {
	c := proto.Clone(req).(*paymentsv1.AddPayeeRequest)
	c.IdempotencyKey = ""
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

func errPayeeRefused() error {
	return paymentserr.New(codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_REFUSED,
		"the payee cannot be added")
}

// AddPayee implements paymentsv1.PaymentServiceServer.
func (s *Service) AddPayee(ctx context.Context, req *paymentsv1.AddPayeeRequest) (*paymentsv1.AddPayeeResponse, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	in, err := validatePayee(req)
	if err != nil {
		return nil, err
	}
	if err := actFor(who, in.customerID.String()); err != nil {
		return nil, err
	}
	if s.sanctions == nil {
		return nil, paymentserr.New(codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_SCREENING_NOT_CONFIGURED,
			"payees cannot be added: no sanctions list is loaded")
	}
	res, err := s.sanctions.ScreenName(in.name)
	if errors.Is(err, sanctions.ErrUnscreenable) {
		return nil, invalid("name", "must contain letters")
	}
	if err != nil {
		return nil, s.internal(ctx, "screen payee", err)
	}
	sc := store.Screening{ListVersion: res.ListVersion}
	switch res.Outcome {
	case sanctions.Match:
		sc.Status = sqlcgen.PaymentsScreeningStatusConfirmedMatch
	case sanctions.Potential:
		sc.Status = sqlcgen.PaymentsScreeningStatusPotentialMatch
	default:
		sc.Status = sqlcgen.PaymentsScreeningStatusClear
	}
	hash, err := payeeHash(req)
	if err != nil {
		return nil, s.internal(ctx, "request hash", err)
	}
	pid, err := s.newID()
	if err != nil {
		return nil, s.internal(ctx, "generate id", err)
	}
	claim := store.Claim{KeyRef: store.KeyRef{ClientID: who.ClientID, Key: req.GetIdempotencyKey()},
		Operation: OpAddPayee, RequestHash: hash}
	var resp *paymentsv1.AddPayeeResponse
	answer := func(p store.Payee) (store.Response, error) {
		if sc.Status == sqlcgen.PaymentsScreeningStatusConfirmedMatch {
			st := paymentserr.Status(codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_REFUSED,
				"the payee cannot be added", nil)
			body, err := proto.Marshal(st.Proto())
			return store.Response{Code: int32(codes.FailedPrecondition), Body: body}, err
		}
		resp = &paymentsv1.AddPayeeResponse{Payee: s.toPayee(p)}
		body, err := proto.Marshal(resp)
		return store.Response{Body: body}, err
	}
	b, p, err := s.store.AddPayeeOnce(ctx, who.Identity, claim,
		store.NewPayee{ID: pid, CustomerID: in.customerID, Iban: in.iban, Name: in.name, AgentBic: in.bic}, sc, answer)
	switch {
	case errors.Is(err, store.ErrDuplicatePayee):
		md := map[string]string{}
		if ex, gerr := s.store.GetLivePayeeByIBAN(ctx, who.Identity, in.customerID, in.iban); gerr == nil {
			md["payee_id"] = ex.ID.String()
		}
		return nil, paymentserr.WithMetadata(codes.AlreadyExists, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_ALREADY_EXISTS,
			"the customer already has this payee", md)
	case err != nil:
		return nil, s.beginError(ctx, err)
	}
	switch b.Outcome {
	case store.Replay:
		var r paymentsv1.AddPayeeResponse
		if err := s.replayInto(ctx, b.Key, &r); err != nil {
			return nil, err
		}
		r.Replayed = true
		return &r, nil
	case store.InProgress:
		return nil, errKeyInProgress()
	}
	s.log.InfoContext(ctx, "payee added", "payee_id", p.ID.String(), "screening", string(sc.Status),
		"list_version", sc.ListVersion, "caller", who.Service)
	if sc.Status == sqlcgen.PaymentsScreeningStatusConfirmedMatch {
		return nil, errPayeeRefused()
	}
	return resp, nil
}

// ListPayees implements paymentsv1.PaymentServiceServer.
func (s *Service) ListPayees(ctx context.Context, req *paymentsv1.ListPayeesRequest) (*paymentsv1.ListPayeesResponse, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return nil, err
	}
	if err := actFor(who, cid.String()); err != nil {
		return nil, err
	}
	ps, err := s.store.ListPayees(ctx, who.Identity, cid)
	if err != nil {
		return nil, s.internal(ctx, "list payees", err)
	}
	resp := &paymentsv1.ListPayeesResponse{}
	for _, p := range ps {
		resp.Payees = append(resp.Payees, s.toPayee(p))
	}
	return resp, nil
}

// DeletePayee implements paymentsv1.PaymentServiceServer. Deleting a payee
// the customer already deleted answers with it again.
func (s *Service) DeletePayee(ctx context.Context, req *paymentsv1.DeletePayeeRequest) (*paymentsv1.DeletePayeeResponse, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return nil, err
	}
	payeeID, err := parseID("payee_id", req.GetPayeeId())
	if err != nil {
		return nil, err
	}
	if err := actFor(who, cid.String()); err != nil {
		return nil, err
	}
	p, err := s.store.DeletePayee(ctx, who.Identity, cid, payeeID)
	if errors.Is(err, store.ErrNotFound) {
		p, err = s.store.GetPayee(ctx, who.Identity, payeeID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (p.CustomerID != cid || !p.DeletedAt.Valid ||
			p.ScreeningStatus == sqlcgen.PaymentsScreeningStatusConfirmedMatch)) {
			return nil, errPayeeNotFound()
		}
	}
	if err != nil {
		return nil, s.internal(ctx, "delete payee", err)
	}
	s.log.InfoContext(ctx, "payee deleted", "payee_id", p.ID.String(), "caller", who.Service)
	return &paymentsv1.DeletePayeeResponse{Payee: s.toPayee(p)}, nil
}

// toPayee is the API form of a payee: masked IBAN and name only.
func (s *Service) toPayee(p store.Payee) *paymentsv1.Payee {
	out := &paymentsv1.Payee{
		Id: p.ID.String(), CustomerId: p.CustomerID.String(),
		IbanMasked: p.IbanMasked.String, NameMasked: p.NameMasked.String, AgentBic: p.AgentBic,
	}
	switch p.ScreeningStatus {
	case sqlcgen.PaymentsScreeningStatusClear:
		out.Screening = paymentsv1.PayeeScreening_PAYEE_SCREENING_CLEAR
	case sqlcgen.PaymentsScreeningStatusNotScreened:
		out.Screening = paymentsv1.PayeeScreening_PAYEE_SCREENING_NOT_SCREENED
	default:
		// A potential match, and (never listed: deleted at once) a confirmed
		// one, both read as under review.
		out.Screening = paymentsv1.PayeeScreening_PAYEE_SCREENING_PENDING_REVIEW
	}
	if p.CreatedAt.Valid {
		out.CreatedAt = timestamppb.New(p.CreatedAt.Time)
		out.AvailableAt = timestamppb.New(p.CreatedAt.Time.Add(s.coolOff))
	}
	return out
}
