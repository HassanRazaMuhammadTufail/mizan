package recon

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Service is the identity reconciliation writes its own database as, and
// the certificate name it presents to the ledger.
const Service = "recon"

// Break statuses.
const (
	StatusOpen      = "open"
	StatusExplained = "explained"
	StatusResolved  = "resolved"
	StatusCleared   = "cleared"
)

// Audit actions.
const (
	ActionOpened    = "break.opened"
	ActionReopened  = "break.reopened"
	ActionCleared   = "break.cleared"
	ActionExplained = "break.explained"
	ActionResolved  = "break.resolved"
)

var (
	// ErrBadRequest is an invalid staff request (actor, reason, status).
	ErrBadRequest = errors.New("recon: invalid request")
	// ErrNotFound is an unknown break.
	ErrNotFound = errors.New("recon: no such break")
	// ErrTransition is a status change the break's status does not allow.
	ErrTransition = errors.New("recon: status change not allowed")
)

// Break is a stored break.
type Break struct {
	ID                 string
	BusinessDate       time.Time
	Key, Type, UETR    string
	PaymentID          string
	LedgerTxnID        string
	Currency           string
	RailNetMinor       int64
	LedgerNetMinor     int64
	FirstVersion       int
	LastVersion        int
	Status             string
	StatusReason       string
	StatusActor        string
	PaymentAmountMinor *int64
}

// Saved is what Save did.
type Saved struct {
	Version int
	New     bool // false: the latest report of the date had the same bytes
}

// AuditEntry is one audit row, as tests and the command read it.
type AuditEntry struct {
	Action, Subject, Actor, Reason, From string
}

// PGStore is reconciliation's own database (migrations/recon), over a pool
// logged in as a member of mizan_recon_app.
type PGStore struct {
	Pool *pgxpool.Pool
}

var auditRec = func() audit.Recorder {
	r, err := audit.NewRecorder("recon")
	if err != nil {
		panic(err)
	}
	return r
}()

func civil(d time.Time) time.Time {
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
}

// Save stores a report for its date unless the latest one has the same
// sha256, and brings the date's breaks in line with it: new breaks are
// opened, breaks seen again get the new version (a cleared one is reopened),
// and open or explained breaks the report no longer has are cleared. All in
// one transaction, serialised per date, audited as system:recon.
func (s PGStore) Save(ctx context.Context, rep Report, body []byte, sha string) (Saved, error) {
	d, err := time.Parse(time.DateOnly, rep.BusinessDate)
	if err != nil {
		return Saved{}, err
	}
	var out Saved
	err = db.WithIdentity(ctx, s.Pool, db.Identity{Service: Service, Actor: Actor}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('recon.report'), hashtext($1))`, rep.BusinessDate); err != nil {
			return err
		}
		var last int
		var lastSHA string
		err := tx.QueryRow(ctx, `SELECT version, report_sha256 FROM recon.reports WHERE business_date = $1
			ORDER BY version DESC LIMIT 1`, d).Scan(&last, &lastSHA)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if lastSHA == sha {
			out = Saved{Version: last}
			return nil
		}
		v := last + 1
		out = Saved{Version: v, New: true}
		if _, err := tx.Exec(ctx, `INSERT INTO recon.reports (business_date, version, report_sha256, report, summary, breaks)
			VALUES ($1, $2, $3, $4, $5, $6)`, d, v, sha, string(body), truncate(rep.Summary(), 2000), rep.Breaks); err != nil {
			return err
		}
		keys := []string{}
		for _, it := range rep.BreakItems() {
			keys = append(keys, it.Key())
			if err := upsertBreak(ctx, tx, d, v, it); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `
			UPDATE recon.breaks SET status = 'cleared', status_actor = $3, status_at = now(),
			  status_reason = 'not found in report version ' || $2::int::text
			WHERE business_date = $1 AND status IN ('open', 'explained') AND NOT (break_key = ANY($4::text[]))
			RETURNING id::text, break_type::text`, d, v, Actor, keys)
		if err != nil {
			return err
		}
		type cleared struct{ id, typ string }
		cl, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cleared, error) {
			var c cleared
			return c, r.Scan(&c.id, &c.typ)
		})
		if err != nil {
			return err
		}
		for _, c := range cl {
			if err := auditRec.Record(ctx, tx, ActionCleared, subject(d, c.id),
				map[string]any{"type": c.typ, "version": v}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func upsertBreak(ctx context.Context, tx pgx.Tx, d time.Time, v int, it Item) error {
	var payID, txnID, uetr any
	if it.PaymentID != "" {
		payID = it.PaymentID
	}
	if len(it.LedgerTxnIDs) > 0 {
		txnID = it.LedgerTxnIDs[0]
	}
	if it.UETR != "" {
		uetr = it.UETR
	}
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO recon.breaks (business_date, break_key, break_type, uetr, payment_id, ledger_txn_id, currency,
		  rail_net_minor, ledger_net_minor, payment_amount_minor, first_version, last_version)
		VALUES ($1, $2, $3::recon.break_type, $4, $5::uuid, $6::uuid, $7, $8, $9, $10, $11, $11)
		ON CONFLICT (business_date, break_key) DO NOTHING
		RETURNING id::text`, d, it.Key(), it.Type, uetr, payID, txnID, it.Currency,
		it.RailNetMinor, it.LedgerNetMinor, it.PaymentAmountMinor, v).Scan(&id)
	if err == nil {
		return auditRec.Record(ctx, tx, ActionOpened, subject(d, id), map[string]any{"type": it.Type, "version": v})
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var was string
	err = tx.QueryRow(ctx, `
		UPDATE recon.breaks b SET last_version = $3,
		  status = CASE WHEN b.status = 'cleared' THEN 'open'::recon.break_status ELSE b.status END,
		  status_actor = CASE WHEN b.status = 'cleared' THEN $4 ELSE b.status_actor END,
		  status_reason = CASE WHEN b.status = 'cleared' THEN 'found again in report version ' || $3::int::text ELSE b.status_reason END,
		  status_at = CASE WHEN b.status = 'cleared' THEN now() ELSE b.status_at END
		FROM (SELECT id, status FROM recon.breaks WHERE business_date = $1 AND break_key = $2 FOR UPDATE) old
		WHERE b.id = old.id
		RETURNING b.id::text, old.status::text`, d, it.Key(), v, Actor).Scan(&id, &was)
	if err != nil {
		return err
	}
	if was == StatusCleared {
		return auditRec.Record(ctx, tx, ActionReopened, subject(d, id), map[string]any{"type": it.Type, "version": v})
	}
	return nil
}

func subject(d time.Time, id string) string { return d.Format(time.DateOnly) + "/" + id }

var staffRE = regexp.MustCompile(`^user:[A-Za-z0-9_.-]{1,64}$`)

func checkStaff(actor, reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	if !staffRE.MatchString(actor) {
		return "", fmt.Errorf("%w: actor must be user:<staff id>", ErrBadRequest)
	}
	if reason == "" || len(reason) > 200 || strings.ContainsFunc(reason, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", fmt.Errorf("%w: reason must be 1 to 200 characters of plain text, ids not personal data", ErrBadRequest)
	}
	return reason, nil
}

// SetStatus moves a break as staff: explained, resolved, or back to open
// from explained. Audited with the actor, the reason and the former status.
func (s PGStore) SetStatus(ctx context.Context, id, to, actor, reason string) error {
	reason, err := checkStaff(actor, reason)
	if err != nil {
		return err
	}
	bid, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("%w: break id", ErrBadRequest)
	}
	var action string
	switch to {
	case StatusExplained:
		action = ActionExplained
	case StatusResolved:
		action = ActionResolved
	case StatusOpen:
		action = ActionReopened
	default:
		return fmt.Errorf("%w: status %q", ErrBadRequest, to)
	}
	return db.WithIdentity(ctx, s.Pool, db.Identity{Service: Service, Actor: actor}, func(tx pgx.Tx) error {
		var from string
		var d time.Time
		err := tx.QueryRow(ctx, `SELECT status::text, business_date FROM recon.breaks WHERE id = $1 FOR UPDATE`, bid).Scan(&from, &d)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		ok := (from == StatusOpen && (to == StatusExplained || to == StatusResolved)) ||
			(from == StatusExplained && (to == StatusResolved || to == StatusOpen))
		if !ok {
			return fmt.Errorf("%w: %s -> %s", ErrTransition, from, to)
		}
		if _, err := tx.Exec(ctx, `UPDATE recon.breaks SET status = $2::recon.break_status, status_reason = $3,
			status_actor = $4, status_at = now() WHERE id = $1`, bid, to, reason, actor); err != nil {
			return err
		}
		return auditRec.Record(ctx, tx, action, subject(d, id), map[string]string{"reason": reason, "from_status": from})
	})
}

// Breaks lists a date's breaks by key.
func (s PGStore) Breaks(ctx context.Context, d time.Time) ([]Break, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id::text, business_date, break_key, break_type::text, coalesce(uetr, ''), coalesce(payment_id::text, ''),
		  coalesce(ledger_txn_id::text, ''), currency, rail_net_minor, ledger_net_minor, payment_amount_minor,
		  first_version, last_version, status::text, coalesce(status_reason, ''), coalesce(status_actor, '')
		FROM recon.breaks WHERE business_date = $1 ORDER BY break_key`, civil(d))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Break, error) {
		var b Break
		err := r.Scan(&b.ID, &b.BusinessDate, &b.Key, &b.Type, &b.UETR, &b.PaymentID, &b.LedgerTxnID, &b.Currency,
			&b.RailNetMinor, &b.LedgerNetMinor, &b.PaymentAmountMinor, &b.FirstVersion, &b.LastVersion,
			&b.Status, &b.StatusReason, &b.StatusActor)
		return b, err
	})
}

// Latest returns a date's latest report bytes and version; version 0 if
// the date has none.
func (s PGStore) Latest(ctx context.Context, d time.Time) ([]byte, int, error) {
	var body string
	var v int
	err := s.Pool.QueryRow(ctx, `SELECT report, version FROM recon.reports WHERE business_date = $1
		ORDER BY version DESC LIMIT 1`, civil(d)).Scan(&body, &v)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	return []byte(body), v, err
}

// Audit lists a date's audit rows in order.
func (s PGStore) Audit(ctx context.Context, d time.Time) ([]AuditEntry, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT action, subject, actor, coalesce(details->>'reason', ''), coalesce(details->>'from_status', '')
		FROM recon.audit_log WHERE subject LIKE $1 || '/%' ORDER BY seq`, civil(d).Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AuditEntry, error) {
		var a AuditEntry
		return a, r.Scan(&a.Action, &a.Subject, &a.Actor, &a.Reason, &a.From)
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
