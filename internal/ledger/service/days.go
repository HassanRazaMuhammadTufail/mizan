package service

import (
	"context"
	"encoding/base64"
	"time"
	_ "time/tzdata" // the image may have no zoneinfo; Asia/Dubai must load anyway
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var errDayNotFound = fail(codes.NotFound, ledgerv1.ErrorReason_ERROR_REASON_BUSINESS_DAY_NOT_FOUND, "no such business day")

const maxCancelReasonLen = 200 // account_change_cancellations.reason

// bankZone is where "today" is decided for CloseBusinessDay: the bank's
// business dates are Asia/Dubai calendar dates.
var bankZone = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Dubai")
	if err != nil {
		panic("service: load Asia/Dubai: " + err.Error()) // embedded by time/tzdata
	}
	return loc
}()

// SealFunc signs the seals of closed days that are still unsigned and
// returns how many it signed. cmd/ledger passes the day-close job's sealer:
// func(ctx) { return sealer.SignPending(ctx, pool) }.
type SealFunc func(ctx context.Context) (int, error)

// SetSealer makes CloseBusinessDay sign the seal of the day it closes before
// it returns. Without one the seal is signed by the day-close job's next
// tick, and the BusinessDay returned says seal_signed = false. Call it
// before serving.
func (s *Service) SetSealer(f SealFunc) { s.seal = f }

// AllowCloseAhead lets CloseBusinessDay close the open day even when its
// date is after today in Asia/Dubai. It is for a ledger whose business days
// are not tied to the wall clock (cmd/ledger's DAY_CLOSE_MANUAL and
// DAY_CLOSE_EVERY, local and demo stacks): there the open day runs ahead of
// the calendar, and without this end of day could never close it. With a
// wall-clock cut-off (production) the check stays: a day is never closed
// before it has begun. Call it before serving.
func (s *Service) AllowCloseAhead() { s.closeAhead = true }

// GetBusinessDay returns the open business day, or the day asked for.
func (s *Service) GetBusinessDay(ctx context.Context, req *ledgerv1.GetBusinessDayRequest) (*ledgerv1.BusinessDay, error) {
	var day *time.Time
	if req.GetBusinessDate() != nil {
		d, err := parseDate("business_date", req.GetBusinessDate())
		if err != nil {
			return nil, err
		}
		day = &d
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	return s.businessDay(ctx, who, day)
}

func (s *Service) businessDay(ctx context.Context, who db.Identity, day *time.Time) (*ledgerv1.BusinessDay, error) {
	d, err := s.store.GetBusinessDay(ctx, who, day)
	if err != nil {
		if day == nil {
			// No open day: only while a close is in flight, or never set up.
			return nil, s.toStatus(ctx, err, fail(codes.Unavailable, ledgerv1.ErrorReason_ERROR_REASON_DAY_CLOSING, "no open business day"))
		}
		return nil, s.toStatus(ctx, err, errDayNotFound)
	}
	return toBusinessDay(d), nil
}

// CloseBusinessDay closes business_date if it is the open day, and only
// then. The decision is made by the database under the exclusive
// business-day lock (store.CloseBusinessDate, shared with the day-close
// job), so racing the job's own cut-off cannot close the next day.
func (s *Service) CloseBusinessDay(ctx context.Context, req *ledgerv1.CloseBusinessDayRequest) (*ledgerv1.BusinessDay, error) {
	if req.GetBusinessDate() == nil {
		return nil, invalid("business_date", "is required")
	}
	day, err := parseDate("business_date", req.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	y, m, d := s.now().In(bankZone).Date()
	if !s.closeAhead && day.After(time.Date(y, m, d, 0, 0, 0, 0, time.UTC)) {
		return nil, invalid("business_date", "is after today in Asia/Dubai")
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	closed, err := s.store.CloseBusinessDay(ctx, who, day)
	if err != nil {
		return nil, s.toStatus(ctx, err, errDayNotFound)
	}
	if closed {
		s.log.InfoContext(ctx, "business day closed", "business_date", day.Format(time.DateOnly),
			"service", who.Service, "actor", who.Actor)
	}
	if s.seal != nil {
		// Signing is retried by the day-close job, so a failure here leaves
		// the day closed with seal_signed = false rather than failing the call.
		if _, err := s.seal(ctx); err != nil {
			s.log.WarnContext(ctx, "sign day seal after close", "business_date", day.Format(time.DateOnly), "error", err.Error())
		}
	}
	return s.businessDay(ctx, who, &day)
}

// ListAccounts lists accounts in id order, one page at a time.
func (s *Service) ListAccounts(ctx context.Context, req *ledgerv1.ListAccountsRequest) (*ledgerv1.ListAccountsResponse, error) {
	var f store.AccountFilter
	if c := req.GetAccountClass(); c != ledgerv1.AccountClass_ACCOUNT_CLASS_UNSPECIFIED {
		dc, ok := accountClasses[c]
		if !ok {
			return nil, invalid("account_class", "is not a known class")
		}
		f.Class = sqlcgen.NullLedgerAccountClass{LedgerAccountClass: dc, Valid: true}
	}
	if req.GetActiveThrough() != nil {
		d, err := parseDate("active_through", req.GetActiveThrough())
		if err != nil {
			return nil, err
		}
		f.ActiveThrough = pgtype.Date{Time: d, Valid: true}
	}
	size, err := pageSize(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	after := uuid.Nil
	if req.GetPageToken() != "" {
		if after, err = decodeAccountsToken(req.GetPageToken(), f); err != nil {
			return nil, err
		}
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.store.ListAccounts(ctx, who, f, after, size)
	if err != nil {
		return nil, s.toStatus(ctx, err, nil)
	}
	out := &ledgerv1.ListAccountsResponse{Accounts: make([]*ledgerv1.Account, 0, len(page.Items))}
	for _, a := range page.Items {
		out.Accounts = append(out.Accounts, &ledgerv1.Account{
			Id:           a.ID.String(),
			Code:         a.Code,
			Type:         accountTypesPB[a.Type],
			AccountClass: accountClassesPB[a.AccountClass],
			Currency:     a.Currency,
			CustomerId:   uuidString(a.CustomerID),
			ProductCode:  a.ProductCode.String,
			Status:       accountStatusesPB[a.Status],
			StatusReason: statusReasonsPB[a.StatusReason],
		})
	}
	if page.NextAfter != uuid.Nil {
		out.NextPageToken = encodeAccountsToken(f, page.NextAfter)
	}
	return out, nil
}

// CancelAccountChange withdraws a waiting change. The database refuses
// another service (NOT_REQUESTER) and an approved change.
func (s *Service) CancelAccountChange(ctx context.Context, req *ledgerv1.CancelAccountChangeRequest) (*ledgerv1.AccountChange, error) {
	changeID, err := parseID("change_id", req.GetChangeId())
	if err != nil {
		return nil, err
	}
	reason := req.GetReason()
	if reason == "" {
		return nil, invalid("reason", "is required")
	}
	if !utf8.ValidString(reason) || utf8.RuneCountInString(reason) > maxCancelReasonLen {
		return nil, invalid("reason", "must be valid UTF-8 of at most 200 characters")
	}
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.CancelAccountChange(ctx, who, changeID, reason); err != nil {
		return nil, s.toStatus(ctx, err, errChangeNotFound)
	}
	return s.accountChange(ctx, who, changeID)
}

// parseDate turns a google.type.Date into a calendar date at UTC midnight.
// A full date is required: no zero year, month or day.
func parseDate(field string, d *date.Date) (time.Time, error) {
	y, m, day := int(d.GetYear()), int(d.GetMonth()), int(d.GetDay())
	if y < 1 || y > 9999 || m < 1 || m > 12 || day < 1 {
		return time.Time{}, invalid(field, "must be a full calendar date")
	}
	t := time.Date(y, time.Month(m), day, 0, 0, 0, 0, time.UTC)
	if t.Day() != day {
		return time.Time{}, invalid(field, "is not a calendar date")
	}
	return t, nil
}

func toBusinessDay(d store.BusinessDay) *ledgerv1.BusinessDay {
	st := ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_OPEN
	if d.Status == sqlcgen.LedgerDayStatusClosed {
		st = ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_CLOSED
	}
	return &ledgerv1.BusinessDay{
		BusinessDate:           pbDate(d.BusinessDate),
		Status:                 st,
		OpenedAt:               timestamp(d.OpenedAt),
		ClosedAt:               timestamp(d.ClosedAt),
		SealSigned:             d.SealSigned,
		UnresolvedExpiredHolds: d.UnresolvedExpiredHolds,
	}
}

// ListAccounts page tokens: version byte, the filters (so a token cannot be
// reused with others), and the last id of the page.
const accountsTokenVersion = 1

func accountsTokenBody(f store.AccountFilter) []byte {
	b := []byte{accountsTokenVersion}
	if f.Class.Valid {
		b = append(b, string(f.Class.LedgerAccountClass)...)
	}
	b = append(b, '|')
	if f.ActiveThrough.Valid {
		b = f.ActiveThrough.Time.AppendFormat(b, time.DateOnly)
	}
	return append(b, '|')
}

func encodeAccountsToken(f store.AccountFilter, after uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString(append(accountsTokenBody(f), after[:]...))
}

func decodeAccountsToken(tok string, f store.AccountFilter) (uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	head := accountsTokenBody(f)
	if err != nil || len(b) != len(head)+16 || string(b[:len(head)]) != string(head) {
		return uuid.Nil, invalid("page_token", "is not a token from a previous page with these filters")
	}
	return uuid.UUID(b[len(head):]), nil
}
