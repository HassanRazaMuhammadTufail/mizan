package seal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Identity is who the sealer writes as. ledger.audit() requires one.
var Identity = db.Identity{Service: "ledger", Actor: "system:seal-signer"}

// Querier runs a read. *pgxpool.Pool, *pgx.Conn and pgx.Tx all satisfy it.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Sealer signs day seals that have no signature yet and verifies the
// signatures stored.
type Sealer struct {
	signer Signer
	key    string
	log    *slog.Logger
}

// NewSealer returns a Sealer that signs with signer, whose transit key is
// named key (recorded in seal_signatures.key_id). log may be nil.
func NewSealer(signer Signer, key string, log *slog.Logger) (*Sealer, error) {
	if signer == nil {
		return nil, errors.New("seal: nil signer")
	}
	if !keyName.MatchString(key) {
		return nil, fmt.Errorf("seal: invalid key name %q", key)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Sealer{signer: signer, key: key, log: log}, nil
}

type pendingSeal struct {
	day    time.Time
	digest []byte
}

// SignPending signs every day seal that has no signature and stores the
// signatures, oldest day first. Run it as a login in mizan_ledger_app, which
// may read day_seals and insert into seal_signatures and nothing more.
//
// It is idempotent and safe to run concurrently: seal_signatures has one row
// per business date (its primary key) and rows can never be changed, so a
// seal that is already signed is skipped, and if two sealers race on the same
// seal the second insert does nothing. Each signature is stored in its own
// short transaction, after the call to OpenBao, so no transaction stays open
// across the network. It returns how many seals this call signed.
func (s *Sealer) SignPending(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	pending, err := s.unsigned(ctx, pool)
	if err != nil {
		return 0, err
	}
	signed := 0
	for _, p := range pending {
		day := p.day.Format(time.DateOnly)
		sig, version, err := s.signer.Sign(ctx, p.digest)
		if err != nil {
			return signed, fmt.Errorf("seal: sign %s: %w", day, err)
		}
		v, raw, err := ParseSignature(sig)
		if err != nil || v != version {
			return signed, fmt.Errorf("seal: sign %s: unexpected signature from signer", day)
		}
		keyID := KeyID(s.key, version)

		inserted := false
		err = db.WithIdentity(ctx, pool, Identity, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `
				INSERT INTO ledger.seal_signatures (business_date, key_id, signature)
				VALUES ($1, $2, $3)
				ON CONFLICT (business_date) DO NOTHING`, p.day, keyID, raw)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return nil // another sealer got there first
			}
			inserted = true
			_, err = tx.Exec(ctx, `SELECT ledger.audit('day_seal.signed', $1, jsonb_build_object('key_id', $2::text))`,
				day, keyID)
			return err
		})
		if err != nil {
			return signed, fmt.Errorf("seal: store signature for %s: %w", day, err)
		}
		if inserted {
			signed++
			s.log.InfoContext(ctx, "day seal signed", slog.String("business_date", day), slog.String("key_id", keyID))
		} else {
			s.log.InfoContext(ctx, "day seal already signed", slog.String("business_date", day))
		}
	}
	return signed, nil
}

func (s *Sealer) unsigned(ctx context.Context, q Querier) ([]pendingSeal, error) {
	rows, err := q.Query(ctx, `
		SELECT s.business_date, s.digest
		FROM ledger.day_seals s
		WHERE NOT EXISTS (SELECT 1 FROM ledger.seal_signatures g WHERE g.business_date = s.business_date)
		ORDER BY s.business_date`)
	if err != nil {
		return nil, fmt.Errorf("seal: read unsigned seals: %w", err)
	}
	defer rows.Close()
	var out []pendingSeal
	for rows.Next() {
		var p pendingSeal
		if err := rows.Scan(&p.day, &p.digest); err != nil {
			return nil, fmt.Errorf("seal: read unsigned seals: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("seal: read unsigned seals: %w", err)
	}
	return out, nil
}

// Problem is one seal whose signature does not check out.
type Problem struct {
	BusinessDate string // YYYY-MM-DD
	Reason       string
}

// Report is the result of VerifyAll.
type Report struct {
	Seals    int       // day seals checked
	Valid    int       // with a valid signature
	Unsigned []string  // business dates with no signature yet
	Invalid  []Problem // signatures that do not verify
}

// OK reports whether every seal is signed and every signature verifies.
// The newest seal may legitimately be unsigned for a moment between the day
// close and the sealer's next run; callers that allow that check Invalid.
func (r Report) OK() bool { return len(r.Invalid) == 0 && len(r.Unsigned) == 0 }

// VerifyAll checks the stored signature of every day seal against the seal's
// stored digest. Together with ledger.verify_ledger(), which checks that each
// stored digest still matches the day's rows and that the digests form one
// chain, this detects a closed day rewritten together with its digests.
//
// A signature that fails to verify, or that OpenBao rejects as malformed, is
// reported in Report.Invalid. Any other failure (OpenBao unreachable, a
// permission error, a database error) is returned as an error, because then
// nothing was proven either way.
func (s *Sealer) VerifyAll(ctx context.Context, q Querier) (Report, error) {
	type row struct {
		day       time.Time
		digest    []byte
		keyID     *string
		signature []byte
	}
	rows, err := q.Query(ctx, `
		SELECT s.business_date, s.digest, g.key_id, g.signature
		FROM ledger.day_seals s
		LEFT JOIN ledger.seal_signatures g ON g.business_date = s.business_date
		ORDER BY s.business_date`)
	if err != nil {
		return Report{}, fmt.Errorf("seal: read seals: %w", err)
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.day, &x.digest, &x.keyID, &x.signature)
		return x, err
	})
	if err != nil {
		return Report{}, fmt.Errorf("seal: read seals: %w", err)
	}

	var rep Report
	for _, x := range all {
		rep.Seals++
		day := x.day.Format(time.DateOnly)
		if x.keyID == nil {
			rep.Unsigned = append(rep.Unsigned, day)
			continue
		}
		key, version, err := ParseKeyID(*x.keyID)
		if err != nil {
			rep.Invalid = append(rep.Invalid, Problem{day, err.Error()})
			continue
		}
		if key != s.key {
			rep.Invalid = append(rep.Invalid, Problem{day, fmt.Sprintf("signed with key %q, expected %q", key, s.key)})
			continue
		}
		valid, err := s.signer.Verify(ctx, x.digest, FormatSignature(version, x.signature))
		var te *TransitError
		switch {
		case errors.As(err, &te) && te.Status == 400:
			rep.Invalid = append(rep.Invalid, Problem{day, "rejected by OpenBao: " + te.Error()})
		case err != nil:
			return rep, fmt.Errorf("seal: verify %s: %w", day, err)
		case !valid:
			rep.Invalid = append(rep.Invalid, Problem{day, "signature does not match the seal digest"})
		default:
			rep.Valid++
		}
	}
	return rep, nil
}
