package eod

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

// StatementsJob writes a month's statements, one account at a time, into
// Dir as <month>-<account id>.json and .txt (the names cmd/statements uses).
//
// Resumable and idempotent: an account whose JSON file is already there and
// verifies (statements.Verify) is skipped, so a rerun after a crash writes
// only the rest. Each file is written to a temporary name and renamed, the
// JSON last, so a JSON file on disk means both are complete. A statement is
// deterministic, so writing one again gives the same bytes.
type StatementsJob struct {
	Generator *statements.Generator
	Dir       string
	// Now is the clock for "when is the month over", default time.Now.
	Now func() time.Time
}

// Month implements StatementWriter.
func (j *StatementsJob) Month(ctx context.Context, month string, accounts []string) (string, error) {
	if j.Generator == nil || j.Dir == "" {
		return "", Permanent(errors.New("statements job needs a generator and a directory"))
	}
	if err := os.MkdirAll(j.Dir, 0o750); err != nil {
		return "", Permanent(fmt.Errorf("statements directory: %w", err))
	}
	written, present := 0, 0
	for _, acct := range accounts {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		base := filepath.Join(j.Dir, month+"-"+acct)
		if existing(base+".json", acct, month) {
			present++
			continue
		}
		st, err := j.Generator.Generate(ctx, statements.Request{AccountID: acct, Month: month})
		switch {
		case errors.Is(err, statements.ErrMonthNotOver):
			// Day close is at the cut-off (18:00 Dubai, say); the month is
			// over in Dubai only at midnight. Wait for it.
			return "", NotYet(err.Error(), j.untilMidnight())
		case errors.Is(err, statements.ErrBalanceMismatch), errors.Is(err, statements.ErrBadLedgerData),
			errors.Is(err, statements.ErrBadRequest), errors.Is(err, statements.ErrTampered):
			return "", Permanent(fmt.Errorf("account %s: %w", acct, err))
		case err != nil:
			return "", fmt.Errorf("account %s: %w", acct, err)
		}
		js, err := st.JSON()
		if err != nil {
			return "", Permanent(fmt.Errorf("account %s: %w", acct, err))
		}
		if err := writeAtomic(base+".txt", st.Text()); err != nil {
			return "", err
		}
		if err := writeAtomic(base+".json", js); err != nil {
			return "", err
		}
		written++
	}
	return fmt.Sprintf("%d statements for %s in %s: %d written, %d already present", len(accounts), month, j.Dir, written, present), nil
}

func (j *StatementsJob) untilMidnight() time.Duration {
	now := time.Now
	if j.Now != nil {
		now = j.Now
	}
	loc, err := time.LoadLocation(statements.Timezone)
	if err != nil {
		return time.Minute
	}
	t := now().In(loc)
	y, m, d := t.Date()
	wait := time.Date(y, m, d+1, 0, 0, 5, 0, loc).Sub(t)
	if wait > 30*time.Minute {
		wait = 30 * time.Minute // check again now and then; the clock may be off
	}
	if wait < time.Second {
		wait = time.Second
	}
	return wait
}

// existing reports whether path holds a valid statement of acct for month.
func existing(path, acct, month string) bool {
	b, err := os.ReadFile(path) //nolint:gosec // our own output directory
	if err != nil {
		return false
	}
	s, err := statements.Decode(b)
	if err != nil || statements.Verify(s) != nil {
		return false
	}
	return s.Account.ID == acct && s.Period.Month == month
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil { //nolint:gosec // statements are for the operator's archive
		return err
	}
	return os.Rename(tmp, path)
}
