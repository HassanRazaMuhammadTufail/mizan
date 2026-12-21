// Package processing is Mizan's card issuer processing (P7.4): it answers
// the card network's ISO 8583 messages and chargeback notices, and moves the
// money in the ledger. See docs/design/card-processing.md.
//
//	0100 authorisation   card checks, then a ledger hold for the amount until the
//	                     authorisation expires -> 0110 approve (field 38) or decline
//	0120 stand-in advice record the network's decision; hold or release to match it
//	0220 capture advice  settle the hold (partly: settle, then hold the rest again);
//	                     without an open hold, post it anyway and flag it
//	0400 reversal        release the hold, or part of it -> 0410
//	0200 refund (200000) credit the customer -> 0210
//	chargeback (HTTPS)   dispute record and a provisional credit, never more than
//	                     was captured and not refunded or already credited
//
// Every frame is deduplicated by MTI, STAN, RRN, transmission time and
// acquirer; a repeated request gets the stored answer byte for byte. Every
// message about one authorisation runs under one lock. Ledger calls are
// planned and committed before they are made, keyed by the message, so a
// retry after a crash never holds, settles or credits twice.
//
// The network edge sees card numbers (field 2) only in memory: it looks up
// the token with the vault's tokenizer, and stores and logs tokens only.
package processing

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// Ledger is what processing needs from the ledger (ledgerclient.Client).
type Ledger interface {
	GetAccount(ctx context.Context, id uuid.UUID) (ledgerclient.Account, error)
	CreateHold(ctx context.Context, m ledgerclient.Movement) (uuid.UUID, error)
	SettleHold(ctx context.Context, m ledgerclient.Movement) (uuid.UUID, error)
	VoidHold(ctx context.Context, m ledgerclient.Movement) (uuid.UUID, error)
	Post(ctx context.Context, m ledgerclient.Movement) (uuid.UUID, error)
	Reverse(ctx context.Context, m ledgerclient.Movement) (uuid.UUID, error)
}

// Vault is the tokenizer side of the card vault (tokens.Tokenizer). Lookup
// is all the network edge uses; Tokenize is for issuing a card.
type Vault interface {
	Lookup(ctx context.Context, pan iso8583.PAN) (tokens.Token, error)
	Tokenize(ctx context.Context, pan iso8583.PAN, expiry iso8583.Expiry) (tokens.Result, error)
}

// Config configures an Engine.
type Config struct {
	// SettlementAccount is the card scheme settlement account
	// (settlement:cards:AED): the other side of holds, captures and refunds.
	SettlementAccount uuid.UUID
	// SuspenseAccount (suspense:AED) funds chargeback provisional credits
	// and captures the customer could not cover.
	SuspenseAccount uuid.UUID
	// AuthValidity is how long a hold lasts: the network's capture window
	// (7 days) plus a day. Default 8 days.
	AuthValidity time.Duration
	// Network is the service name the network's certificate must carry;
	// default "simulators".
	Network string
	Now     func() time.Time
	Logger  *slog.Logger
	// MaxInFlight bounds messages processed at once. Each holds one pooled
	// connection for its lock and uses another for its writes, so the pool
	// needs at least 2*MaxInFlight+2 connections. Default 4.
	MaxInFlight int
}

// Engine processes card messages.
type Engine struct {
	cfg    Config
	st     *store.Store
	vault  Vault
	ledger Ledger
	log    *slog.Logger
	now    func() time.Time
	slots  chan struct{}
}

// New returns an Engine.
func New(st *store.Store, vault Vault, ledger Ledger, cfg Config) (*Engine, error) {
	if st == nil || vault == nil || ledger == nil {
		return nil, errors.New("processing: store, vault and ledger are required")
	}
	if cfg.SettlementAccount == uuid.Nil || cfg.SuspenseAccount == uuid.Nil {
		return nil, errors.New("processing: settlement and suspense accounts are required")
	}
	if cfg.AuthValidity <= 0 {
		cfg.AuthValidity = 8 * 24 * time.Hour
	}
	if cfg.Network == "" {
		cfg.Network = "simulators"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 4
	}
	return &Engine{cfg: cfg, st: st, vault: vault, ledger: ledger, now: cfg.Now,
		log: cfg.Logger.With(slog.String("component", "card-processing")), slots: make(chan struct{}, cfg.MaxInFlight)}, nil
}

// ErrBadMessage means a frame is not one the issuer accepts (undecodable,
// an unsupported MTI, a malformed field 90). It carries no field values.
var ErrBadMessage = errors.New("processing: message not accepted")

// msgKey is the network's identity of a frame.
type msgKey struct {
	mti, acq, stan, rrn, time string
}

func (k msgKey) params() sqlcgen.GetMessageByKeyParams {
	return sqlcgen.GetMessageByKeyParams{Mti: k.mti, AcquirerID: k.acq, Stan: k.stan, Rrn: k.rrn, TransmissionTime: k.time}
}

// ledgerKey is the idempotency key of step n of this message.
func (k msgKey) ledgerKey(n int) string {
	return fmt.Sprintf("cards:%s:%s:%s:%s:%s:%d", k.mti, normAcq(k.acq), k.stan, k.rrn, k.time, n)
}

// authKey names an authorisation as the network does: the 0100's acquirer,
// STAN and transmission time.
type authKey struct{ acq, stan, time string }

func (a authKey) String() string { return a.acq + ":" + a.stan + ":" + a.time }

func (a authKey) params() sqlcgen.GetAuthorisationByKeyParams {
	return sqlcgen.GetAuthorisationByKeyParams{AcquirerID: a.acq, Stan: a.stan, TransmissionTime: a.time}
}

func normAcq(s string) string {
	t := strings.TrimLeft(s, "0")
	if t == "" {
		return "0"
	}
	return t
}

// authKeyOf returns the authorisation a message is about: itself for 0100
// and 0120, field 90 for the others.
func authKeyOf(m *iso8583.Message) (authKey, error) {
	switch m.MTI {
	case iso8583.MTIAuthRequest, iso8583.MTIAuthAdvice:
		return authKey{normAcq(m.AcquirerID), m.STAN, m.TransmissionDateTime}, nil
	}
	od := m.OriginalData
	if len(od) != 42 || od[:4] != iso8583.MTIAuthRequest {
		return authKey{}, fmt.Errorf("%w: field 90 does not name an authorisation", ErrBadMessage)
	}
	return authKey{normAcq(od[20:31]), od[4:10], od[10:20]}, nil
}

// Handle processes one decoded frame and returns the answer frame to send
// (nil for an advice). An error means no answer: the caller closes the
// connection, and the network treats it as a failed exchange.
func (e *Engine) Handle(ctx context.Context, m *iso8583.Message) ([]byte, error) {
	switch m.MTI {
	case iso8583.MTIAuthRequest, iso8583.MTIAuthAdvice, iso8583.MTIFinancialAdvice,
		iso8583.MTIReversalRequest, iso8583.MTIFinancialReq:
	default:
		return nil, fmt.Errorf("%w: MTI %s", ErrBadMessage, m.MTI)
	}
	ak, err := authKeyOf(m)
	if err != nil {
		return nil, err
	}
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release, err := e.st.Lock(ctx, "cards:auth:"+ak.String())
	if err != nil {
		return nil, err
	}
	defer release()

	k := msgKey{m.MTI, m.AcquirerID, m.STAN, m.RRN, m.TransmissionDateTime}
	row, err := e.st.Q.GetMessageByKey(ctx, k.params())
	switch err := store.Err(err); {
	case err == nil:
		e.log.Info("duplicate message", "mti", m.MTI, "stan", m.STAN, "rrn", m.RRN, "state", row.State)
		if row.State == stPending {
			if row, err = e.resume(ctx, row); err != nil && row.Response == nil {
				return nil, err
			}
		}
		return row.Response, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	if err := e.resumeOpen(ctx, ak); err != nil {
		return nil, err
	}
	switch m.MTI {
	case iso8583.MTIAuthRequest:
		return e.authorise(ctx, m, k, ak)
	case iso8583.MTIAuthAdvice:
		return nil, e.standIn(ctx, m, k, ak)
	case iso8583.MTIFinancialAdvice:
		return nil, e.capture(ctx, m, k, ak)
	case iso8583.MTIReversalRequest:
		return e.reverse(ctx, m, k, ak)
	default:
		return e.refund(ctx, m, k, ak)
	}
}

// Message states.
const (
	stPending  = "pending"
	stAwaiting = "awaiting_auth"
	stMsgDone  = "done"
)

// newMessage builds the insert for m.
func newMessage(m *iso8583.Message, ak authKey, authID uuid.UUID, state string, steps []Step) sqlcgen.InsertMessageParams {
	p := sqlcgen.InsertMessageParams{
		ID: uuid.Must(uuid.NewV7()), Mti: m.MTI, AcquirerID: m.AcquirerID, Stan: m.STAN, Rrn: m.RRN,
		TransmissionTime: m.TransmissionDateTime, AuthKey: ak.String(), ProcessingCode: m.ProcessingCode,
		TerminalID: m.TerminalID, AmountMinor: m.Amount, Currency: m.Currency, State: state, Steps: encodeSteps(steps),
	}
	if authID != uuid.Nil {
		p.AuthID = pgtype.UUID{Bytes: authID, Valid: true}
	}
	return p
}

// doneMessage records a message decided without any ledger call.
func (e *Engine) doneMessage(ctx context.Context, p sqlcgen.InsertMessageParams, code string, resp []byte, outcome string) error {
	p.State = stMsgDone
	p.DoneAt = pgtype.Timestamptz{Time: e.now(), Valid: true}
	p.Response = resp
	if code != "" {
		p.ResponseCode = pgtype.Text{String: code, Valid: true}
	}
	p.Outcome = pgtype.Text{String: outcome, Valid: outcome != ""}
	_, err := e.st.Q.InsertMessage(ctx, p)
	return store.Err(err)
}

func (e *Engine) messageSink(id uuid.UUID) stepSink {
	return func(ctx context.Context, q *sqlcgen.Queries, steps []Step) error {
		return q.SetMessageSteps(ctx, sqlcgen.SetMessageStepsParams{ID: id, Steps: encodeSteps(steps)})
	}
}

// resume finishes a pending message: resends its undecided steps, then
// applies its outcome. The returned row is the latest.
func (e *Engine) resume(ctx context.Context, row sqlcgen.CardsMessage) (sqlcgen.CardsMessage, error) {
	steps, err := decodeSteps(row.Steps)
	if err != nil {
		return row, err
	}
	var authID uuid.UUID
	if row.AuthID.Valid {
		authID = row.AuthID.Bytes
	}
	if err := e.runSteps(ctx, authID, steps, e.messageSink(row.ID)); err != nil {
		return row, err
	}
	if err := e.finish(ctx, row, steps); err != nil {
		return row, err
	}
	out, err := e.st.Q.GetMessage(ctx, row.ID)
	return out, store.Err(err)
}

// resumeOpen finishes every pending message about ak, oldest first, so a
// new message is planned on the state they leave.
func (e *Engine) resumeOpen(ctx context.Context, ak authKey) error {
	rows, err := e.st.Q.OpenMessagesForAuthKey(ctx, ak.String())
	if err != nil {
		return store.Err(err)
	}
	for _, r := range rows {
		if r.State != stPending {
			continue
		}
		e.log.Warn("finishing a message left pending", "mti", r.Mti, "stan", r.Stan, "rrn", r.Rrn)
		if _, err := e.resume(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// finish applies a message's outcome once its steps are decided.
func (e *Engine) finish(ctx context.Context, row sqlcgen.CardsMessage, steps []Step) error {
	switch row.Mti {
	case iso8583.MTIAuthRequest:
		return e.finishAuthorise(ctx, row, steps)
	case iso8583.MTIAuthAdvice:
		return e.finishStandIn(ctx, row, steps)
	case iso8583.MTIFinancialAdvice:
		return e.finishCapture(ctx, row, steps)
	case iso8583.MTIReversalRequest:
		return e.finishReverse(ctx, row, steps)
	case iso8583.MTIFinancialReq:
		return e.finishRefund(ctx, row, steps)
	}
	return fmt.Errorf("processing: cannot finish MTI %s", row.Mti)
}

// markDone records a finished message, its authorisation's new state and
// the event that announces it (nil for none) in one transaction.
func (e *Engine) markDone(ctx context.Context, row sqlcgen.CardsMessage, steps []Step, effect int64, code string, resp []byte,
	outcome string, auth *sqlcgen.CardsAuthorisation, ev *outbox.Event,
) error {
	return e.st.TxEvents(ctx, func(q *sqlcgen.Queries, emit store.Emit) error {
		if auth != nil {
			if err := q.UpdateAuthorisation(ctx, authUpdate(*auth)); err != nil {
				return err
			}
		}
		if ev != nil {
			if err := emit(*ev); err != nil {
				return err
			}
		}
		return q.UpdateMessage(ctx, sqlcgen.UpdateMessageParams{
			ID: row.ID, AuthID: row.AuthID, EffectMinor: effect, State: stMsgDone, Steps: encodeSteps(steps),
			ResponseCode: pgtype.Text{String: code, Valid: code != ""}, Response: resp,
			Outcome: pgtype.Text{String: outcome, Valid: outcome != ""},
			DoneAt:  pgtype.Timestamptz{Time: e.now(), Valid: true},
		})
	})
}

func authUpdate(a sqlcgen.CardsAuthorisation) sqlcgen.UpdateAuthorisationParams {
	return sqlcgen.UpdateAuthorisationParams{ID: a.ID, State: a.State, ResponseCode: a.ResponseCode, AuthCode: a.AuthCode,
		StandIn: a.StandIn, CapturedMinor: a.CapturedMinor, ReversedMinor: a.ReversedMinor, RefundedMinor: a.RefundedMinor,
		ChargedBackMinor: a.ChargedBackMinor, Flags: a.Flags}
}

func addFlag(a *sqlcgen.CardsAuthorisation, f string) {
	for _, x := range a.Flags {
		if x == f {
			return
		}
	}
	a.Flags = append(a.Flags, f)
}

// answer encodes the answer to a request message, from what its row holds.
// Field 2 is never echoed.
func answer(row sqlcgen.CardsMessage, code, authCode string) ([]byte, error) {
	mti := map[string]string{iso8583.MTIAuthRequest: iso8583.MTIAuthResponse, iso8583.MTIFinancialReq: iso8583.MTIFinancialResp,
		iso8583.MTIReversalRequest: iso8583.MTIReversalResp}[row.Mti]
	r := iso8583.Message{MTI: mti, ProcessingCode: row.ProcessingCode, Amount: row.AmountMinor,
		TransmissionDateTime: row.TransmissionTime, STAN: row.Stan, AcquirerID: row.AcquirerID, RRN: row.Rrn,
		TerminalID: row.TerminalID, Currency: row.Currency, ResponseCode: code}
	if code == iso8583.RespApproved {
		r.AuthCode = authCode
	}
	return iso8583.Encode(&r)
}

// rowOf is the message row a request would have, for answering requests
// decided before any row exists.
func rowOf(p sqlcgen.InsertMessageParams) sqlcgen.CardsMessage {
	return sqlcgen.CardsMessage{ID: p.ID, Mti: p.Mti, AcquirerID: p.AcquirerID, Stan: p.Stan, Rrn: p.Rrn,
		TransmissionTime: p.TransmissionTime, AuthKey: p.AuthKey, AuthID: p.AuthID, ProcessingCode: p.ProcessingCode,
		TerminalID: p.TerminalID, AmountMinor: p.AmountMinor, Currency: p.Currency, State: p.State, Steps: p.Steps}
}

// decline answers and records a request decided without the ledger.
func (e *Engine) decline(ctx context.Context, p sqlcgen.InsertMessageParams, code, outcome string) ([]byte, error) {
	resp, err := answer(rowOf(p), code, "")
	if err != nil {
		return nil, err
	}
	if err := e.doneMessage(ctx, p, code, resp, outcome); err != nil {
		return nil, err
	}
	e.log.Info("declined", "mti", p.Mti, "stan", p.Stan, "rrn", p.Rrn, "response_code", code, "outcome", outcome)
	return resp, nil
}

// insertPending writes a new authorisation (if given) and a pending
// message with its plan, committed before any ledger call.
func (e *Engine) insertPending(ctx context.Context, auth *sqlcgen.InsertAuthorisationParams, p sqlcgen.InsertMessageParams) (sqlcgen.CardsMessage, error) {
	var row sqlcgen.CardsMessage
	err := e.st.Tx(ctx, func(q *sqlcgen.Queries) error {
		if auth != nil {
			if _, err := q.InsertAuthorisation(ctx, *auth); err != nil {
				return err
			}
		}
		var err error
		row, err = q.InsertMessage(ctx, p)
		return err
	})
	return row, err
}

func (e *Engine) getAuth(ctx context.Context, id pgtype.UUID) (sqlcgen.CardsAuthorisation, error) {
	a, err := e.st.Q.GetAuthorisation(ctx, id.Bytes)
	return a, store.Err(err)
}

// authCodeChars is the alphabet of field 38 approval codes: no I or O, so
// a code read aloud is not mistaken for 1 or 0. It is not a secret.
const authCodeChars = "ABCDEFGHJKLMNPQRSTUVWXYZ" + "0123456789"

func newAuthCode() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = authCodeChars[int(b[i])%len(authCodeChars)]
	}
	return string(b[:]), nil
}

// alphaCurrency maps field 49 to the ledger's currency code. Only AED card
// accounts exist.
var alphaCurrency = map[string]string{"784": "AED"}

// Recover finishes messages and disputes left pending for longer than
// olderThan (a crash, or a ledger that was unreachable). cmd/cards runs it
// periodically; a message's own repeat, or the next message about the same
// authorisation, finishes it sooner.
func (e *Engine) Recover(ctx context.Context, olderThan time.Duration) (int, error) {
	before := pgtype.Timestamptz{Time: e.now().Add(-olderThan), Valid: true}
	rows, err := e.st.Q.StalePendingMessages(ctx, sqlcgen.StalePendingMessagesParams{Before: before, MaxRows: 100})
	if err != nil {
		return 0, store.Err(err)
	}
	n := 0
	for _, r := range rows {
		release, err := e.st.Lock(ctx, "cards:auth:"+r.AuthKey)
		if err != nil {
			return n, err
		}
		cur, err := e.st.Q.GetMessage(ctx, r.ID)
		if err == nil && cur.State == stPending {
			_, err = e.resume(ctx, cur)
			if err == nil {
				n++
			}
		}
		release()
		if err != nil {
			return n, store.Err(err)
		}
	}
	ds, err := e.st.Q.StalePendingDisputes(ctx, sqlcgen.StalePendingDisputesParams{Before: before, MaxRows: 100})
	if err != nil {
		return n, store.Err(err)
	}
	for _, d := range ds {
		if _, err := e.resumeDisputeLocked(ctx, d.ChargebackID); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// RunRecovery calls Recover every interval until ctx ends.
func (e *Engine) RunRecovery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := e.Recover(ctx, every); err != nil {
				e.log.Warn("recovery pass failed", "error", err.Error())
			} else if n > 0 {
				e.log.Info("recovered pending card work", "count", n)
			}
		}
	}
}
