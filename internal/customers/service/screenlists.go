package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// ListFiles are the paths of the two screening lists: the UN consolidated
// list (XML) and the PEP list (CSV), as internal/screening reads them.
type ListFiles struct {
	UN, PEP string
}

// listSet is one loaded generation of the lists. It is immutable; a reload
// builds a new one and swaps it in.
type listSet struct {
	screener *screening.Screener
	version  string // the label stored on customers: un-<12 hex>.pep-<12 hex>
	un, pep  [sha256.Size]byte
	entries  int
}

// Lists holds the loaded sanctions and PEP lists. It loads once at start
// (a failure to load is a failure to start: a bank must not run unscreened)
// and reloads on demand (Reload; cmd/customers calls it on SIGHUP and on an
// interval). A failed reload keeps the lists already loaded and says so.
// Safe for concurrent use.
type Lists struct {
	files ListFiles
	cfg   screening.Config
	lim   screening.Limits

	mu  sync.Mutex // serialises reloads
	cur atomic.Pointer[listSet]
}

// LoadLists loads both lists. Raw list names are never logged or put in an
// error by the engine; this package adds only the file path.
func LoadLists(files ListFiles, cfg screening.Config, lim screening.Limits) (*Lists, error) {
	l := &Lists{files: files, cfg: cfg, lim: lim}
	set, err := l.read()
	if err != nil {
		return nil, err
	}
	l.cur.Store(set)
	return l, nil
}

// readAll reads a list file, refusing one over the size limit. It returns
// the bytes that were parsed, so the hash is of exactly what was loaded.
func readAll(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the path is operator configuration, not request data
	if err != nil {
		return nil, fmt.Errorf("screening list: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("screening list %s: %w", path, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("screening list %s: larger than %d bytes", path, limit)
	}
	return b, nil
}

func (l *Lists) read() (*listSet, error) {
	unBytes, err := readAll(l.files.UN, l.lim.MaxBytes)
	if err != nil {
		return nil, err
	}
	pepBytes, err := readAll(l.files.PEP, l.lim.MaxBytes)
	if err != nil {
		return nil, err
	}
	un, err := screening.LoadUNXML(bytes.NewReader(unBytes), l.lim)
	if err != nil {
		return nil, fmt.Errorf("screening list %s: %w", l.files.UN, err)
	}
	pep, err := screening.LoadPEPCSV(bytes.NewReader(pepBytes), l.lim)
	if err != nil {
		return nil, fmt.Errorf("screening list %s: %w", l.files.PEP, err)
	}
	entries := append(un, pep...)
	if len(entries) == 0 {
		return nil, errors.New("screening list: both lists are empty")
	}
	scr, err := screening.NewScreener(entries, l.cfg)
	if err != nil {
		return nil, fmt.Errorf("screening list: %w", err)
	}
	set := &listSet{screener: scr, un: sha256.Sum256(unBytes), pep: sha256.Sum256(pepBytes), entries: len(entries)}
	set.version = "un-" + hex.EncodeToString(set.un[:6]) + ".pep-" + hex.EncodeToString(set.pep[:6])
	return set, nil
}

// Version is the label of the lists in use, stored on each customer and
// result. It changes exactly when either file's bytes change.
func (l *Lists) Version() string { return l.cur.Load().version }

// Entries is how many listed entries (both lists) are in use.
func (l *Lists) Entries() int { return l.cur.Load().entries }

// Reload re-reads both files. If either fails to load, the lists in use
// stay (a half-written file must not unscreen the bank) and the error is
// returned. changed is true when the new version differs.
func (l *Lists) Reload() (changed bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	set, err := l.read()
	if err != nil {
		return false, err
	}
	old := l.cur.Load()
	l.cur.Store(set)
	return set.version != old.version, nil
}

func (l *Lists) current() *listSet { return l.cur.Load() }

// RunReload reloads on every receive from hup and every interval (0 means
// only on hup) until ctx ends. onChange, if set, runs after a reload that
// changed the version. Failures are logged by file and error and the old
// lists stay in use.
func (l *Lists) RunReload(ctx context.Context, every time.Duration, hup <-chan struct{}, log *slog.Logger, onChange func(context.Context)) {
	var tick <-chan time.Time
	if every > 0 {
		t := time.NewTicker(every)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
		case <-tick:
		}
		changed, err := l.Reload()
		switch {
		case err != nil:
			log.ErrorContext(ctx, "screening list reload failed; keeping the lists in use",
				"version", l.Version(), "error", err.Error())
		case changed:
			log.InfoContext(ctx, "screening lists reloaded", "version", l.Version(), "entries", l.Entries())
			if onChange != nil {
				onChange(ctx)
			}
		}
	}
}
