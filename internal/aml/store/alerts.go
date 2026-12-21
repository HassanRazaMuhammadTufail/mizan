package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Filter narrows ListAlerts. Zero fields match everything.
type Filter struct {
	Statuses   []AlertStatus
	Rule       string
	CustomerID string
	AssignedTo string
}

// PageKey is where a page starts: after the alert raised at CreatedAt with
// ID, newest first. The zero key is the first page.
type PageKey struct {
	CreatedAt time.Time
	ID        string
}

// ListAlerts returns up to limit alerts after key, newest first. The read
// is audited with its filters (ids and codes only).
func (s *Store) ListAlerts(ctx context.Context, id db.Identity, f Filter, key PageKey, limit int) ([]Alert, error) {
	statuses := make([]string, len(f.Statuses))
	for i, st := range f.Statuses {
		statuses[i] = string(st)
	}
	p := sqlcgen.ListAlertsParams{Statuses: statuses, Rule: text(f.Rule), CustomerID: text(f.CustomerID),
		AssignedTo: text(f.AssignedTo), MaxRows: int32(limit)} // #nosec G115 -- callers bound limit
	if key.ID != "" {
		p.BeforeAt = pgtype.Timestamptz{Time: key.CreatedAt, Valid: true}
		p.BeforeID = text(key.ID)
	}
	var out []Alert
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		if out, err = q.ListAlerts(ctx, p); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, "alert.listed", "alerts", map[string]any{
			"statuses": statuses, "rule": f.Rule, "customer_id": f.CustomerID, "assigned_to": f.AssignedTo,
			"returned": len(out)})
	})
	return out, err
}

// GetAlert returns an alert and its history, oldest first, and audits the
// read.
func (s *Store) GetAlert(ctx context.Context, id db.Identity, alertID string) (Alert, []HistoryEntry, error) {
	var a Alert
	var h []HistoryEntry
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		if a, err = q.GetAlert(ctx, alertID); err != nil {
			return err
		}
		if h, err = q.AlertHistory(ctx, alertID); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionAlertViewed, alertID, map[string]any{"version": a.Version})
	})
	return a, h, err
}

// AssignAlert puts an open or under-review alert under review by assignee
// (user:<id>).
func (s *Store) AssignAlert(ctx context.Context, id db.Identity, alertID, assignee string) (Alert, error) {
	return s.review(ctx, id, alertID, ActionAlertAssigned, map[string]any{"assignee": assignee}, false,
		func(q *sqlcgen.Queries) (Alert, error) {
			return q.AssignAlert(ctx, sqlcgen.AssignAlertParams{ID: alertID, AssignedTo: text(assignee)})
		})
}

// CloseAlert closes an open, under-review or escalated alert with no
// action. An escalated alert with a live STR is refused (ErrLiveStr, by the
// database).
func (s *Store) CloseAlert(ctx context.Context, id db.Identity, alertID string, reason CloseReason) (Alert, error) {
	return s.review(ctx, id, alertID, ActionAlertClosed, map[string]any{"close_reason": string(reason)}, true,
		func(q *sqlcgen.Queries) (Alert, error) {
			return q.CloseAlert(ctx, sqlcgen.CloseAlertParams{ID: alertID,
				CloseReason: sqlcgen.NullAmlCloseReason{AmlCloseReason: reason, Valid: true}})
		})
}

// EscalateAlert sends an open or under-review alert to STR drafting.
func (s *Store) EscalateAlert(ctx context.Context, id db.Identity, alertID string) (Alert, error) {
	return s.review(ctx, id, alertID, ActionAlertEscalated, map[string]any{}, false,
		func(q *sqlcgen.Queries) (Alert, error) { return q.EscalateAlert(ctx, alertID) })
}

// review locks the alert, refuses a change its status does not allow with
// a StatusError, applies it and audits it, in one transaction. fromEscalated
// also allows an escalated alert (closing). The database's trigger enforces
// the same rules as a backstop.
func (s *Store) review(ctx context.Context, id db.Identity, alertID, action string, details map[string]any,
	fromEscalated bool, change func(q *sqlcgen.Queries) (Alert, error)) (Alert, error) {
	var out Alert
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		cur, err := q.LockAlert(ctx, alertID)
		if err != nil {
			return err
		}
		if cur.Status != StatusOpen && cur.Status != StatusUnderReview && (!fromEscalated || cur.Status != StatusEscalated) {
			return StatusError{Status: cur.Status}
		}
		if out, err = change(q); err != nil {
			return err
		}
		details["from"], details["to"], details["version"] = string(cur.Status), string(out.Status), out.Version
		return s.audit.Record(ctx, tx, action, alertID, details)
	})
	return out, err
}
