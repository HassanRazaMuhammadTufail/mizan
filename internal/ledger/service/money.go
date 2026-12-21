package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var (
	errKeyReused = fail(codes.AlreadyExists, ledgerv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED,
		"the idempotency key was used for a different request")
	errHoldNotFound = fail(codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_FOUND, "no such hold")
	errHoldNotOpen  = fail(codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_HOLD_NOT_OPEN,
		"the transaction is not an open hold")
	errTxnNotFound   = fail(codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_TRANSACTION_NOT_FOUND, "no such transaction")
	errNotReversible = fail(codes.FailedPrecondition, ledgerv1.ErrorReason_ERROR_REASON_NOT_REVERSIBLE,
		"only posted money can be reversed")
)

// shape is what a stored transaction looks like when an RPC recorded it. A
// key replayed on a different RPC is a different request even if the two
// encodings happen to hash alike.
type shape struct {
	kind     sqlcgen.LedgerTxnKind
	reversal bool
}

// Post moves money now.
func (s *Service) Post(ctx context.Context, req *ledgerv1.PostRequest) (*ledgerv1.Transaction, error) {
	m := moneyFields{req.GetIdempotencyKey(), req.GetCode(), req.GetDescription(), req.GetExternalRef(), req.GetCounterpartyRef()}
	if err := m.validate(); err != nil {
		return nil, err
	}
	legs, err := validateEntries(req.GetEntries())
	if err != nil {
		return nil, err
	}
	return s.record(ctx, req, m, shape{kind: sqlcgen.LedgerTxnKindPosted},
		func(who db.Identity, p *store.PostParams) error {
			p.Legs = legs
			return s.checkAccounts(ctx, who, legs)
		})
}

// CreateHold reserves money without moving it.
func (s *Service) CreateHold(ctx context.Context, req *ledgerv1.CreateHoldRequest) (*ledgerv1.Transaction, error) {
	m := moneyFields{req.GetIdempotencyKey(), req.GetCode(), req.GetDescription(), req.GetExternalRef(), req.GetCounterpartyRef()}
	if err := m.validate(); err != nil {
		return nil, err
	}
	legs, err := validateEntries(req.GetEntries())
	if err != nil {
		return nil, err
	}
	expires, err := validateExpiry(req.GetExpiresAt())
	if err != nil {
		return nil, err
	}
	return s.record(ctx, req, m, shape{kind: sqlcgen.LedgerTxnKindPending},
		func(who db.Identity, p *store.PostParams) error {
			p.Txn.ExpiresAt = expires
			p.Legs = legs
			return s.checkAccounts(ctx, who, legs)
		})
}

// SettleHold posts a hold for its full amount (amount_minor 0) or less. A
// partial settle is only defined for a hold with one debit and one credit
// leg: both legs are settled for the amount and the rest is released.
func (s *Service) SettleHold(ctx context.Context, req *ledgerv1.SettleHoldRequest) (*ledgerv1.Transaction, error) {
	m := moneyFields{req.GetIdempotencyKey(), req.GetCode(), req.GetDescription(), req.GetExternalRef(), req.GetCounterpartyRef()}
	if err := m.validate(); err != nil {
		return nil, err
	}
	holdID, err := parseID("pending_id", req.GetPendingId())
	if err != nil {
		return nil, err
	}
	amount := req.GetAmountMinor()
	if amount < 0 {
		return nil, invalid("amount_minor", "must not be negative; zero settles the full hold")
	}
	return s.record(ctx, req, m, shape{kind: sqlcgen.LedgerTxnKindPostPending},
		func(who db.Identity, p *store.PostParams) error {
			hold, err := s.openHold(ctx, who, holdID)
			if err != nil {
				return err
			}
			p.Txn.PendingID = pgUUID(holdID)
			p.Legs, err = settleLegs(hold.Entries, amount)
			return err
		})
}

// settleLegs works out a settlement's entries from the hold's.
func settleLegs(held []sqlcgen.ListTransactionEntriesRow, amount int64) ([]store.Leg, error) {
	legs := make([]store.Leg, 0, len(held))
	for _, e := range held {
		legs = append(legs, store.Leg{AccountID: e.AccountID, Currency: e.Currency, Side: e.Side, Amount: e.Amount})
	}
	if amount == 0 {
		return legs, nil
	}
	if len(legs) != 2 || legs[0].Side == legs[1].Side {
		return nil, invalid("amount_minor", "a partial amount needs a hold with exactly one debit and one credit entry")
	}
	// More than the hold is the database's rule (AMOUNT_EXCEEDS_HOLD).
	legs[0].Amount, legs[1].Amount = amount, amount
	return legs, nil
}

// VoidHold releases a hold.
func (s *Service) VoidHold(ctx context.Context, req *ledgerv1.VoidHoldRequest) (*ledgerv1.Transaction, error) {
	m := moneyFields{req.GetIdempotencyKey(), req.GetCode(), req.GetDescription(), req.GetExternalRef(), req.GetCounterpartyRef()}
	if err := m.validate(); err != nil {
		return nil, err
	}
	holdID, err := parseID("pending_id", req.GetPendingId())
	if err != nil {
		return nil, err
	}
	return s.record(ctx, req, m, shape{kind: sqlcgen.LedgerTxnKindVoidPending},
		func(who db.Identity, p *store.PostParams) error {
			if _, err := s.openHold(ctx, who, holdID); err != nil {
				return err
			}
			p.Txn.PendingID = pgUUID(holdID)
			return nil
		})
}

// Reverse posts the mirror image of a posted transaction: the same
// accounts, currencies and amounts on the opposite sides, as a posted
// transaction with reverses_id set, under the code the caller names.
func (s *Service) Reverse(ctx context.Context, req *ledgerv1.ReverseRequest) (*ledgerv1.Transaction, error) {
	m := moneyFields{req.GetIdempotencyKey(), req.GetCode(), req.GetDescription(), req.GetExternalRef(), req.GetCounterpartyRef()}
	if err := m.validate(); err != nil {
		return nil, err
	}
	origID, err := parseID("reverses_id", req.GetReversesId())
	if err != nil {
		return nil, err
	}
	return s.record(ctx, req, m, shape{kind: sqlcgen.LedgerTxnKindPosted, reversal: true},
		func(who db.Identity, p *store.PostParams) error {
			orig, err := s.store.GetTransaction(ctx, who, origID)
			if err != nil {
				return s.toStatus(ctx, err, errTxnNotFound)
			}
			if orig.Kind != sqlcgen.LedgerTxnKindPosted && orig.Kind != sqlcgen.LedgerTxnKindPostPending {
				return errNotReversible
			}
			p.Txn.ReversesID = pgUUID(origID)
			for _, e := range orig.Entries {
				side := sqlcgen.LedgerEntrySideDebit
				if e.Side == sqlcgen.LedgerEntrySideDebit {
					side = sqlcgen.LedgerEntrySideCredit
				}
				p.Legs = append(p.Legs, store.Leg{AccountID: e.AccountID, Currency: e.Currency, Side: side, Amount: e.Amount})
			}
			// Reversed twice is the database's rule (ALREADY_REVERSED).
			return nil
		})
}

// record is the idempotent write every money RPC shares:
//
//  1. If the calling service already used the key, answer from the stored
//     transaction: the original result with replayed = true when the request
//     hashes the same, IDEMPOTENCY_KEY_REUSED when it does not.
//  2. Otherwise build the transaction (build sets the kind-specific columns
//     and legs, and may refuse) and post it.
//  3. If that fails, look the key up again before answering. A concurrent
//     identical request may have won the race, and its result is the answer,
//     whichever constraint or check the loser tripped over (the key, the
//     hold's single resolution, the single reversal, or a hold already seen
//     as settled). This costs one more read on a failed request only.
func (s *Service) record(ctx context.Context, req proto.Message, m moneyFields, want shape,
	build func(who db.Identity, p *store.PostParams) error,
) (*ledgerv1.Transaction, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	hash, err := requestHash(req)
	if err != nil {
		s.log.ErrorContext(ctx, "hash request", "error", err.Error())
		return nil, errInternal()
	}
	if t, done, err := s.replay(ctx, who, m.key, hash, want); done {
		return t, err
	}

	txnID, err := s.id()
	if err != nil {
		return nil, err
	}
	p := store.PostParams{Txn: m.header(txnID, want.kind, hash)}
	err = build(who, &p)
	if err == nil {
		var posted store.Posted
		if posted, err = s.store.Post(ctx, who, p); err == nil {
			return toTransaction(recorded(p, posted), false), nil
		}
	}

	if ctx.Err() == nil {
		if t, done, rerr := s.replay(ctx, who, m.key, hash, want); done {
			return t, rerr
		}
	}
	if errors.Is(err, store.ErrIdempotencyKeyExists) {
		// The key exists but cannot be read back: not the caller's fault.
		s.log.ErrorContext(ctx, "idempotency key exists but was not found")
		return nil, errInternal()
	}
	return nil, s.toStatus(ctx, err, nil)
}

// replay answers from a transaction already recorded under the key. done
// is false when there is none.
func (s *Service) replay(ctx context.Context, who db.Identity, key string, hash []byte, want shape) (*ledgerv1.Transaction, bool, error) {
	t, err := s.store.GetTransactionByKey(ctx, who, who.Service, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, s.toStatus(ctx, err, nil)
	}
	if !bytes.Equal(t.RequestHash, hash) || t.Kind != want.kind || t.ReversesID.Valid != want.reversal {
		return nil, true, errKeyReused
	}
	return toTransaction(t, true), true, nil
}

// openHold returns a hold that is neither settled nor voided. Expiry is
// checked by the database when settling (HOLD_NOT_OPEN); an expired hold can
// still be voided.
func (s *Service) openHold(ctx context.Context, who db.Identity, holdID uuid.UUID) (store.Hold, error) {
	hold, err := s.store.GetHold(ctx, who, holdID)
	if err != nil {
		return hold, s.toStatus(ctx, err, errHoldNotFound)
	}
	if hold.Kind != sqlcgen.LedgerTxnKindPending || hold.ResolutionID.Valid {
		return hold, errHoldNotOpen
	}
	return hold, nil
}

// checkAccounts refuses legs on accounts that do not exist or hold another
// currency. The database would refuse both too, but as one foreign-key
// error that cannot tell them apart. Status and funds stay the database's
// rules: they must be checked under the account lock.
func (s *Service) checkAccounts(ctx context.Context, who db.Identity, legs []store.Leg) error {
	if len(legs) == 0 {
		return nil
	}
	seen := make(map[uuid.UUID]bool, len(legs))
	ids := make([]uuid.UUID, 0, len(legs))
	for _, l := range legs {
		if !seen[l.AccountID] {
			seen[l.AccountID] = true
			ids = append(ids, l.AccountID)
		}
	}
	rows, err := s.store.GetAccountsByIDs(ctx, who, ids)
	if err != nil {
		return s.toStatus(ctx, err, nil)
	}
	currency := make(map[uuid.UUID]string, len(rows))
	for _, r := range rows {
		currency[r.ID] = r.Currency
	}
	for i, l := range legs {
		c, ok := currency[l.AccountID]
		if !ok {
			return fail(codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND,
				fmt.Sprintf("entries[%d]: no such account", i))
		}
		if c != l.Currency {
			return fail(codes.InvalidArgument, ledgerv1.ErrorReason_ERROR_REASON_CURRENCY_MISMATCH,
				fmt.Sprintf("entries[%d]: currency %s is not the account's currency", i, l.Currency))
		}
	}
	return nil
}
