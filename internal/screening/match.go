package screening

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Band classifies a score.
type Band int

// Bands, in increasing severity.
const (
	BandClear Band = iota
	BandPotential
	BandStrong
)

func (b Band) String() string {
	switch b {
	case BandStrong:
		return "strong"
	case BandPotential:
		return "potential"
	default:
		return "clear"
	}
}

// Config holds the thresholds and weights. DefaultConfig documents the
// defaults and how they were chosen.
type Config struct {
	// Potential and Strong are the band thresholds on the final score.
	Potential, Strong float64
	// TokenFloor is the minimum Jaro-Winkler similarity for two tokens to be
	// paired at all; weaker pairs contribute nothing.
	TokenFloor float64
	// LowAliasWeight multiplies the score of a low-quality alias match.
	LowAliasWeight float64
	// SingleTokenCap caps the name score when one side is a single token and
	// the other is not, so a lone common first name cannot match.
	SingleTokenCap float64
	// MinReport is the lowest final score returned in results.
	MinReport float64
	// SecondaryGate is the minimum name score before date of birth and
	// nationality are looked at, so they never create a match alone.
	SecondaryGate float64
	// Secondary adjustments added to the name score.
	DOBExact, DOBYear, DOBMismatch, NatMatch, NatMismatch float64
}

// DefaultConfig returns the defaults. They were tuned on the tune half of
// the labelled set in eval_test.go and reported on the other half:
//
//   - Potential 0.80: a full-name match missing one of three tokens scores
//     about 0.83, a typo in one of three tokens about 0.97, while two names
//     sharing only a common first name score under 0.55.
//   - Strong 0.95: every token matched, allowing small spelling differences,
//     or an exact match on a good alias.
//   - TokenFloor 0.85: above the Jaro-Winkler of unrelated Arabic-pattern
//     names (typically 0.5 to 0.8) and below one-letter spelling variants
//     (0.9 and up).
func DefaultConfig() Config {
	return Config{
		Potential: 0.80, Strong: 0.95, TokenFloor: 0.85,
		LowAliasWeight: 0.85, SingleTokenCap: 0.60, MinReport: 0.60,
		SecondaryGate: 0.70,
		DOBExact:      0.06, DOBYear: 0.03, DOBMismatch: -0.10,
		NatMatch: 0.02, NatMismatch: -0.04,
	}
}

// Validate checks the configuration is coherent.
func (c Config) Validate() error {
	switch {
	case !(0 < c.Potential && c.Potential < c.Strong && c.Strong <= 1):
		return errors.New("screening: need 0 < Potential < Strong <= 1")
	case c.TokenFloor <= 0 || c.TokenFloor > 1:
		return errors.New("screening: TokenFloor out of range")
	case c.LowAliasWeight <= 0 || c.LowAliasWeight > 1:
		return errors.New("screening: LowAliasWeight out of range")
	case c.SingleTokenCap <= 0 || c.SingleTokenCap > 1:
		return errors.New("screening: SingleTokenCap out of range")
	case c.MinReport < 0 || c.MinReport > c.Potential:
		return errors.New("screening: MinReport must be in [0, Potential]")
	case c.SecondaryGate < 0 || c.SecondaryGate > 1:
		return errors.New("screening: SecondaryGate out of range")
	case c.DOBExact < 0 || c.DOBYear < 0 || c.NatMatch < 0 || c.DOBMismatch > 0 || c.NatMismatch > 0:
		return errors.New("screening: secondary adjustment signs wrong")
	}
	return nil
}

// Query is the party being screened. Date of birth (YYYY, YYYY-MM or
// YYYY-MM-DD) and nationality are optional.
type Query struct {
	Name        string
	DateOfBirth string
	Nationality string
}

// TokenPair records two tokens paired during matching.
type TokenPair struct {
	Query, Listed string
	Similarity    float64
}

// Explanation says why a result scored as it did. It contains normalised
// names and is for the calling service only: never log it, put it in an
// error, or show it to the customer.
type Explanation struct {
	MatchedName       string // "primary", "alias (good)" or "alias (low)"
	Tokens            []TokenPair
	UnmatchedQuery    []string
	UnmatchedListed   []string
	NameScore         float64 // before alias weight and secondary factors
	AliasWeight       float64
	SingleTokenCapped bool
	DOB               string // unknown, exact, year or mismatch
	Nationality       string // unknown, match or mismatch
	Adjustment        float64
}

// Result is one candidate that scored at least MinReport.
type Result struct {
	EntryID     string
	List        string
	Kind        Kind
	Score       float64
	Band        Band
	Explanation Explanation
}

// Screener scores names against a fixed list. It is immutable after
// construction and safe for concurrent use.
type Screener struct {
	cfg     Config
	entries []Entry
}

// NewScreener validates cfg and returns a screener over entries (copied by
// reference; do not mutate them afterwards).
func NewScreener(entries []Entry, cfg Config) (*Screener, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Screener{cfg: cfg, entries: entries}, nil
}

// Len is the number of entries screened against.
func (s *Screener) Len() int { return len(s.entries) }

// BandFor maps a score to a band using the configured thresholds.
func (s *Screener) BandFor(score float64) Band {
	switch {
	case score >= s.cfg.Strong:
		return BandStrong
	case score >= s.cfg.Potential:
		return BandPotential
	}
	return BandClear
}

// Screen scores q against every entry and returns candidates at or above
// MinReport, best first; ties break by entry id then list name. An empty
// result means clear. Errors never contain the query values.
func (s *Screener) Screen(q Query) ([]Result, error) {
	qt, err := Normalise(q.Name)
	if err != nil {
		return nil, fmt.Errorf("screening: query name: %w", err)
	}
	var dob DOB
	hasDOB := strings.TrimSpace(q.DateOfBirth) != ""
	if hasDOB {
		if dob, err = ParseDOB(q.DateOfBirth); err != nil {
			return nil, err
		}
	}
	nat := ""
	if nt, err := Normalise(q.Nationality); err == nil {
		nat = strings.Join(nt, " ")
	} else if strings.TrimSpace(q.Nationality) != "" && !errors.Is(err, ErrEmptyName) {
		return nil, fmt.Errorf("screening: query nationality: %w", err)
	}

	var out []Result
	for i := range s.entries {
		e := &s.entries[i]
		best, bestIdx, bestCap := -1.0, -1, false
		for ni := range e.Names {
			n := &e.Names[ni]
			sc, capped := s.nameScore(qt, n.Tokens)
			if n.Quality == QualityLow {
				sc *= s.cfg.LowAliasWeight
			}
			if sc > best {
				best, bestIdx, bestCap = sc, ni, capped
			}
		}
		if bestIdx < 0 {
			continue
		}
		adj, dobS, natS := 0.0, "ignored", "ignored"
		if best >= s.cfg.SecondaryGate {
			adj, dobS, natS = s.secondary(e, dob, hasDOB, nat)
		}
		final := min(1, max(0, best+adj))
		if final < s.cfg.MinReport {
			continue
		}
		n := e.Names[bestIdx]
		pairs, uq, ul := s.pairs(qt, n.Tokens)
		w := 1.0
		if n.Quality == QualityLow {
			w = s.cfg.LowAliasWeight
		}
		out = append(out, Result{
			EntryID: e.ID, List: e.List, Kind: e.Kind, Score: final, Band: s.BandFor(final),
			Explanation: Explanation{
				MatchedName: n.Quality.String(), Tokens: pairs, UnmatchedQuery: uq, UnmatchedListed: ul,
				NameScore: best / w, AliasWeight: w, SingleTokenCapped: bestCap,
				DOB: dobS, Nationality: natS, Adjustment: adj,
			},
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].EntryID != out[j].EntryID {
			return out[i].EntryID < out[j].EntryID
		}
		return out[i].List < out[j].List
	})
	return out, nil
}

// assign greedily pairs tokens by descending similarity (ties: lowest query
// index, then lowest listed index) and returns the pairing. Pairs below
// TokenFloor are never made.
func (s *Screener) assign(q, c []string, visit func(qi, ci int, sim float64)) (sum float64) {
	var sims [MaxTokens][MaxTokens]float64
	var usedQ, usedC uint32
	for i := range q {
		for j := range c {
			sims[i][j] = JaroWinkler(q[i], c[j])
		}
	}
	for range min(len(q), len(c)) {
		bi, bj, bs := -1, -1, s.cfg.TokenFloor-1e-12
		for i := range q {
			if usedQ&(1<<uint(i)) != 0 {
				continue
			}
			for j := range c {
				if usedC&(1<<uint(j)) == 0 && sims[i][j] > bs {
					bi, bj, bs = i, j, sims[i][j]
				}
			}
		}
		if bi < 0 || bj < 0 {
			break
		}
		usedQ |= 1 << uint(bi)
		usedC |= 1 << uint(bj)
		sum += bs
		if visit != nil {
			visit(bi, bj, bs)
		}
	}
	return sum
}

// nameScore compares two token sets. Coverage of the shorter name counts
// most, so a missing middle name costs little, while the longer name's
// coverage keeps a two-token query from fully matching a four-token entry.
func (s *Screener) nameScore(q, c []string) (float64, bool) {
	sum := s.assign(q, c, nil)
	short, long := min(len(q), len(c)), max(len(q), len(c))
	score := 0.75*sum/float64(short) + 0.25*sum/float64(long)
	if short == 1 && long > 1 && score > s.cfg.SingleTokenCap {
		return s.cfg.SingleTokenCap, true
	}
	return score, false
}

func (s *Screener) pairs(q, c []string) (pairs []TokenPair, uq, ul []string) {
	var usedQ, usedC [MaxTokens]bool
	s.assign(q, c, func(qi, ci int, sim float64) {
		usedQ[qi], usedC[ci] = true, true
		pairs = append(pairs, TokenPair{Query: q[qi], Listed: c[ci], Similarity: sim})
	})
	for i, t := range q {
		if !usedQ[i] {
			uq = append(uq, t)
		}
	}
	for j, t := range c {
		if !usedC[j] {
			ul = append(ul, t)
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].Query < pairs[j].Query })
	return pairs, uq, ul
}

// secondary returns the adjustment from date of birth and nationality.
func (s *Screener) secondary(e *Entry, dob DOB, hasDOB bool, nat string) (adj float64, dobS, natS string) {
	dobS, natS = "unknown", "unknown"
	if hasDOB && len(e.DOBs) > 0 {
		dobS = "mismatch"
		for _, d := range e.DOBs {
			switch compareDOB(dob, d) {
			case "exact":
				dobS = "exact"
			case "year":
				if dobS != "exact" {
					dobS = "year"
				}
			}
		}
		switch dobS {
		case "exact":
			adj += s.cfg.DOBExact
		case "year":
			adj += s.cfg.DOBYear
		default:
			adj += s.cfg.DOBMismatch
		}
	}
	if nat != "" && len(e.Nationalities) > 0 {
		natS = "mismatch"
		for _, n := range e.Nationalities {
			if n == nat {
				natS = "match"
			}
		}
		if natS == "match" {
			adj += s.cfg.NatMatch
		} else {
			adj += s.cfg.NatMismatch
		}
	}
	return adj, dobS, natS
}

func compareDOB(a, b DOB) string {
	if a.Year != b.Year {
		return "mismatch"
	}
	if a.Month != 0 && a.Day != 0 && b.Month != 0 && b.Day != 0 && (a.Month == b.Month && a.Day == b.Day) {
		return "exact"
	}
	return "year"
}
