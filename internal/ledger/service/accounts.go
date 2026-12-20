package service

import (
	"context"
	"encoding/base64"
	"encoding/binary"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var (
	errAccountNotFound = fail(codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND, "no such account")
	errAccountExists   = fail(codes.AlreadyExists, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_EXISTS,
		"an account with this code exists with different attributes")
	errChangeNotFound = fail(codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_CHANGE_NOT_FOUND, "no such account change")
)

// OpenAccount creates an account, or returns the existing account with the
// same code when its attributes match (ACCOUNT_EXISTS otherwise).
func (s *Service) OpenAccount(ctx context.Context, req *ledgerv1.OpenAccountRequest) (*ledgerv1.Account, error) {
	p, err := validateOpenAccount(req)
	if err != nil {
		return nil, err
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if p.ID, err = s.id(); err != nil {
		return nil, err
	}
	accountID, err := s.store.OpenAccount(ctx, who, p)
	if err != nil {
		// Insert first, look up on conflict: a check before the insert would
		// race with a concurrent open of the same code.
		if !isReason(err, ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_EXISTS) {
			return nil, s.toStatus(ctx, err, nil)
		}
		if accountID, err = s.store.GetAccountByCode(ctx, who, p.Code); err != nil {
			return nil, s.toStatus(ctx, err, errAccountExists)
		}
		existing, err := s.store.GetAccount(ctx, who, accountID)
		if err != nil {
			return nil, s.toStatus(ctx, err, errAccountExists)
		}
		if !sameAttributes(existing, p) {
			return nil, errAccountExists
		}
		return toAccount(existing, s.now()), nil
	}
	return s.account(ctx, who, accountID)
}

func sameAttributes(a sqlcgen.GetAccountRow, p store.OpenAccountParams) bool {
	return a.Type == p.Type && a.AccountClass == p.AccountClass && a.Currency == p.Currency &&
		a.CustomerID == p.CustomerID && a.ProductCode.String == p.ProductCode.String &&
		a.BalanceLimit == p.BalanceLimit && a.OverdraftLimit == p.OverdraftLimit && a.IsHot == p.IsHot
}

// GetAccount returns an account with its balances.
func (s *Service) GetAccount(ctx context.Context, req *ledgerv1.GetAccountRequest) (*ledgerv1.Account, error) {
	accountID, err := parseID("account_id", req.GetAccountId())
	if err != nil {
		return nil, err
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	return s.account(ctx, who, accountID)
}

func (s *Service) account(ctx context.Context, who db.Identity, accountID uuid.UUID) (*ledgerv1.Account, error) {
	a, err := s.store.GetAccount(ctx, who, accountID)
	if err != nil {
		return nil, s.toStatus(ctx, err, errAccountNotFound)
	}
	// The balance view adds waiting hot-account deltas, so the balances are
	// exact as of the read for every account.
	return toAccount(a, s.now()), nil
}

// ListEntries returns one page of an account's entries, newest first.
func (s *Service) ListEntries(ctx context.Context, req *ledgerv1.ListEntriesRequest) (*ledgerv1.ListEntriesResponse, error) {
	accountID, err := parseID("account_id", req.GetAccountId())
	if err != nil {
		return nil, err
	}
	size, err := pageSize(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	var before int64
	if req.GetPageToken() != "" {
		if before, err = decodePageToken(req.GetPageToken(), accountID); err != nil {
			return nil, err
		}
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.store.ListEntries(ctx, who, accountID, before, size)
	if err != nil {
		return nil, s.toStatus(ctx, err, nil)
	}
	if len(page.Items) == 0 && before == 0 {
		// An account with no entries and no account look the same here.
		found, err := s.store.GetAccountsByIDs(ctx, who, []uuid.UUID{accountID})
		if err != nil {
			return nil, s.toStatus(ctx, err, nil)
		}
		if len(found) == 0 {
			return nil, errAccountNotFound
		}
	}
	out := &ledgerv1.ListEntriesResponse{}
	for _, e := range page.Items {
		out.Items = append(out.Items, &ledgerv1.ListEntriesResponse_Item{
			Entry:         toEntry(e.AccountID, e.Side, e.Amount, e.Currency),
			TransactionId: e.TransactionID.String(),
			Kind:          txnKindsPB[e.Kind],
			Code:          e.Code,
			Description:   e.Description.String,
			ExternalRef:   e.ExternalRef.String,
			EffectiveDate: pbDate(e.EffectiveDate),
			PostedAt:      timestamp(e.PostedAt),
		})
	}
	if page.NextBefore != 0 {
		out.NextPageToken = encodePageToken(accountID, page.NextBefore)
	}
	return out, nil
}

// Page tokens are opaque to callers: version byte, the account id (so a
// token cannot be used on another account) and the entry-id cursor.
const pageTokenVersion = 1

func encodePageToken(accountID uuid.UUID, before int64) string {
	b := make([]byte, 0, 1+16+8)
	b = append(b, pageTokenVersion)
	b = append(b, accountID[:]...)
	b = binary.BigEndian.AppendUint64(b, uint64(before)) //nolint:gosec // entry ids are positive
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodePageToken(tok string, accountID uuid.UUID) (int64, error) {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || len(b) != 1+16+8 || b[0] != pageTokenVersion || uuid.UUID(b[1:17]) != accountID {
		return 0, invalid("page_token", "is not a token from a previous page of this account")
	}
	before := int64(binary.BigEndian.Uint64(b[17:])) //nolint:gosec // checked positive below
	if before <= 0 {
		return 0, invalid("page_token", "is not a token from a previous page of this account")
	}
	return before, nil
}

// RequestAccountChange files a change to an account's status or limits.
func (s *Service) RequestAccountChange(ctx context.Context, req *ledgerv1.RequestAccountChangeRequest) (*ledgerv1.AccountChange, error) {
	p, err := validateAccountChange(req)
	if err != nil {
		return nil, err
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	changeID, err := s.store.RequestAccountChange(ctx, who, p)
	if err != nil {
		return nil, s.toStatus(ctx, err, errAccountNotFound)
	}
	return s.accountChange(ctx, who, changeID)
}

// ApproveAccountChange applies a waiting change (maker-checker).
func (s *Service) ApproveAccountChange(ctx context.Context, req *ledgerv1.ApproveAccountChangeRequest) (*ledgerv1.AccountChange, error) {
	changeID, err := parseID("change_id", req.GetChangeId())
	if err != nil {
		return nil, err
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.store.ApproveAccountChange(ctx, who, changeID); err != nil {
		return nil, s.toStatus(ctx, err, errChangeNotFound)
	}
	return s.accountChange(ctx, who, changeID)
}

func (s *Service) accountChange(ctx context.Context, who db.Identity, changeID uuid.UUID) (*ledgerv1.AccountChange, error) {
	c, err := s.store.GetAccountChange(ctx, who, changeID)
	if err != nil {
		return nil, s.toStatus(ctx, err, errChangeNotFound)
	}
	return toAccountChange(c), nil
}
