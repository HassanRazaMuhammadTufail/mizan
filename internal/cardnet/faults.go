package cardnet

import (
	"errors"
	"fmt"
	"math/rand"
)

// Mode is a kind of fault.
type Mode string

// Fault modes. Each applies to one operation, named in its comment.
const (
	// ModeIssuerTimeout (authorise): the 0100 is sent and the network gives
	// up at once, as if the issuer had not answered in time. The issuer's
	// late 0110 is never read. The network stands in (0120, maybe 0400).
	ModeIssuerTimeout Mode = "issuer_timeout"
	// ModeDuplicateAuth (authorise): the identical 0100 frame (same STAN,
	// RRN, time) is delivered twice.
	ModeDuplicateAuth Mode = "duplicate_auth"
	// ModeDuplicateCapture (capture): the identical 0220 frame is delivered twice.
	ModeDuplicateCapture Mode = "duplicate_capture"
	// ModeCaptureBeforeAuth (authorise): the 0100 is held back (state
	// "deferred") so a capture sent now reaches the issuer first; POST
	// .../release then sends the 0100.
	ModeCaptureBeforeAuth Mode = "capture_before_auth"
	// ModeCaptureAfterExpiry (capture): the network sends a 0220 although
	// the authorisation has expired on the business date.
	ModeCaptureAfterExpiry Mode = "capture_after_expiry"
	// ModeReversalRacesCapture (capture): a full 0400 and the 0220 are both
	// sent, in an order chosen by Rule.Order or the seeded source.
	ModeReversalRacesCapture Mode = "reversal_races_capture"
	// ModeChargebackAfterRefund (chargeback): the network raises a chargeback
	// for money already refunded, so the cardholder would be paid twice.
	ModeChargebackAfterRefund Mode = "chargeback_after_refund"
)

var authModes = map[Mode]bool{ModeIssuerTimeout: true, ModeDuplicateAuth: true, ModeCaptureBeforeAuth: true}

var allModes = map[Mode]bool{
	ModeIssuerTimeout: true, ModeDuplicateAuth: true, ModeCaptureBeforeAuth: true,
	ModeDuplicateCapture: true, ModeCaptureAfterExpiry: true, ModeReversalRacesCapture: true,
	ModeChargebackAfterRefund: true,
}

// Order values for ModeReversalRacesCapture.
const (
	OrderReversalFirst = "reversal_first"
	OrderCaptureFirst  = "capture_first"
)

// Rule installs a fault. Token, MerchantID and AuthID narrow where it
// applies (empty matches all; AuthID is not allowed on authorise modes, as
// the authorisation does not exist yet). Count limits how many times it
// applies; zero is without limit.
type Rule struct {
	ID         int    `json:"id"`
	Mode       Mode   `json:"mode"`
	Token      string `json:"token,omitempty"`
	MerchantID string `json:"merchant_id,omitempty"`
	AuthID     string `json:"auth_id,omitempty"`
	Count      int    `json:"count,omitempty"`
	Order      string `json:"order,omitempty"`

	used int
}

func (r *Rule) validate() error {
	if !allModes[r.Mode] {
		return fmt.Errorf("unknown fault mode %q", r.Mode)
	}
	if authModes[r.Mode] && r.AuthID != "" {
		return errors.New("auth_id cannot narrow a fault that applies when authorising")
	}
	if r.Count < 0 {
		return errors.New("count cannot be negative")
	}
	if r.Order != "" && (r.Mode != ModeReversalRacesCapture || (r.Order != OrderReversalFirst && r.Order != OrderCaptureFirst)) {
		return errors.New("order is only for reversal_races_capture: reversal_first or capture_first")
	}
	return nil
}

// Counters counts faults that landed and the traffic the network handled.
type Counters struct {
	Applied map[Mode]int `json:"applied"`
	// Messages counts frames by "<mti> sent" and "<mti> received".
	Messages map[string]int `json:"messages"`
	// Timeouts is exchanges that got no answer in time; StandIns the 0120
	// advices sent for them; IssuerErrors every other failed exchange.
	Timeouts     int `json:"timeouts"`
	StandIns     int `json:"stand_ins"`
	IssuerErrors int `json:"issuer_errors"`
	// DuplicateMismatch counts duplicate 0100s the issuer answered
	// differently the second time: a failed dedupe.
	DuplicateMismatch int `json:"duplicate_mismatch"`
}

type faults struct {
	rules   []*Rule
	nextID  int
	applied map[Mode]int
	rng     *rand.Rand
}

func newFaults(seed int64) *faults {
	return &faults{nextID: 1, applied: map[Mode]int{}, rng: rand.New(rand.NewSource(seed))} //nolint:gosec // seeded simulator randomness
}

func (f *faults) add(r Rule) (Rule, error) {
	if err := r.validate(); err != nil {
		return Rule{}, err
	}
	r.ID, r.used = f.nextID, 0
	f.nextID++
	f.rules = append(f.rules, &r)
	return r, nil
}

func (f *faults) remove(id int) bool {
	for i, r := range f.rules {
		if r.ID == id {
			f.rules = append(f.rules[:i], f.rules[i+1:]...)
			return true
		}
	}
	return false
}

func (f *faults) clear() { f.rules = nil }

func (f *faults) list() []Rule {
	out := make([]Rule, 0, len(f.rules))
	for _, r := range f.rules {
		out = append(out, *r)
	}
	return out
}

// take reports whether a rule for mode matches and, if so, consumes one use
// of it and counts the fault. It returns the rule's Order.
func (f *faults) take(mode Mode, token, merchant, authID string) (order string, ok bool) {
	for i, r := range f.rules {
		if r.Mode != mode || (r.Token != "" && r.Token != token) ||
			(r.MerchantID != "" && r.MerchantID != merchant) || (r.AuthID != "" && r.AuthID != authID) {
			continue
		}
		r.used++
		f.applied[mode]++
		order = r.Order
		if r.Count > 0 && r.used >= r.Count {
			f.rules = append(f.rules[:i], f.rules[i+1:]...)
		}
		return order, true
	}
	return "", false
}
