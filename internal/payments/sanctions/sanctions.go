// Package sanctions screens the names payments handles (a payee a customer
// saves, the debtor of an inbound pacs.008) against the sanctions list,
// with the engine the customers service uses for customers
// (internal/screening). Payments screens against the UN consolidated
// (sanctions) list only: a politically exposed person is not a reason to
// refuse a payment, so the PEP list stays with customer due diligence.
//
// A name is never logged, returned in an error or kept by this package.
package sanctions

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// Outcome is what screening a name found.
type Outcome int

// Outcomes, in increasing severity.
const (
	// Clear: no listed name scored in the potential band.
	Clear Outcome = iota
	// Potential: a listed name scored in the potential band, or the name
	// could not be screened at all. A person must look before money moves.
	Potential
	// Match: a listed name scored in the strong band.
	Match
)

func (o Outcome) String() string {
	switch o {
	case Potential:
		return "potential_match"
	case Match:
		return "match"
	}
	return "clear"
}

// Result is the outcome and the version of the list that produced it,
// recorded with every decision.
type Result struct {
	Outcome     Outcome
	ListVersion string
}

// ErrUnscreenable means the name has no token the engine can compare (only
// punctuation or digits). Callers decide: a payee is refused as invalid,
// an inbound debtor is treated as a potential match.
var ErrUnscreenable = errors.New("sanctions: the name cannot be screened")

// List is a loaded sanctions list. It is immutable and safe for concurrent
// use.
type List struct {
	screener *screening.Screener
	version  string
}

// maxListBytes bounds the list file read.
const maxListBytes = 64 << 20

// LoadUNFile reads a UN consolidated list (XML) from path.
func LoadUNFile(path string, cfg screening.Config, lim screening.Limits) (*List, error) {
	f, err := os.Open(path) //nolint:gosec // the path is operator configuration, not request data
	if err != nil {
		return nil, fmt.Errorf("sanctions list: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxListBytes+1))
	if err != nil {
		return nil, fmt.Errorf("sanctions list %s: %w", path, err)
	}
	if len(b) > maxListBytes {
		return nil, fmt.Errorf("sanctions list %s: larger than %d bytes", path, maxListBytes)
	}
	return LoadUN(b, cfg, lim)
}

// LoadUN parses a UN consolidated list (XML). The version is "un-" and the
// first 12 hex digits of the file's SHA-256, the same label the customers
// service records for that file.
func LoadUN(b []byte, cfg screening.Config, lim screening.Limits) (*List, error) {
	entries, err := screening.LoadUNXML(bytes.NewReader(b), lim)
	if err != nil {
		return nil, fmt.Errorf("sanctions list: %w", err)
	}
	if len(entries) == 0 {
		return nil, errors.New("sanctions list: the list is empty")
	}
	s, err := screening.NewScreener(entries, cfg)
	if err != nil {
		return nil, fmt.Errorf("sanctions list: %w", err)
	}
	sum := sha256.Sum256(b)
	return &List{screener: s, version: "un-" + hex.EncodeToString(sum[:6])}, nil
}

// Version is the label of the list, stored with each screening result.
func (l *List) Version() string { return l.version }

// ScreenName screens one name. Only the best candidate's band counts.
func (l *List) ScreenName(name string) (Result, error) {
	r := Result{ListVersion: l.version}
	results, err := l.screener.Screen(screening.Query{Name: name})
	if errors.Is(err, screening.ErrEmptyName) {
		return r, ErrUnscreenable
	}
	if err != nil {
		// The engine's errors never carry the name.
		return r, err
	}
	for _, res := range results {
		switch res.Band {
		case screening.BandStrong:
			r.Outcome = Match
			return r, nil
		case screening.BandPotential:
			r.Outcome = Potential
		}
	}
	return r, nil
}
