package rail

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"time"
)

// Mode is a kind of fault.
type Mode string

// Fault modes.
const (
	// ModeDelay waits (Delay plus up to Jitter) before processing.
	ModeDelay Mode = "delay"
	// ModeTimeout makes the submission hang: the caller gets no answer and no
	// pacs.002. Unless the rule sets settle=false, the transfer still settles
	// silently, so the caller's outcome is unknown but money moved.
	ModeTimeout Mode = "timeout"
	// ModeFail rejects with RJCT and Code (default AC04).
	ModeFail Mode = "fail"
	// ModeDuplicate delivers the pacs.002 twice.
	ModeDuplicate Mode = "duplicate"
	// ModeOutOfOrder delivers PDNG after the final status.
	ModeOutOfOrder Mode = "out_of_order"
	// ModeDrop accepts the transfer and never settles or answers it.
	ModeDrop Mode = "drop"
	// ModeLateACSC settles, but delivers the ACSC only after Delay (default
	// 2s), by which time the caller has given up.
	ModeLateACSC Mode = "late_acsc"
)

var allModes = []Mode{ModeDelay, ModeTimeout, ModeFail, ModeDuplicate, ModeOutOfOrder, ModeDrop, ModeLateACSC}

func (m Mode) valid() bool {
	for _, a := range allModes {
		if a == m {
			return true
		}
	}
	return false
}

// Duration is a time.Duration that reads from JSON as "250ms".
type Duration time.Duration

// MarshalJSON writes the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// UnmarshalJSON reads a duration string, or a number of nanoseconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case string:
		p, err := time.ParseDuration(x)
		if err != nil {
			return err
		}
		*d = Duration(p)
	case float64:
		*d = Duration(time.Duration(x))
	default:
		return fmt.Errorf("duration must be a string such as \"250ms\"")
	}
	return nil
}

// Rule makes one kind of fault happen to matching submissions.
type Rule struct {
	ID   int  `json:"id"`
	Mode Mode `json:"mode"`
	// Participant limits the rule to transfers sent by this BIC; UETR to one
	// transfer. Both empty matches everything.
	Participant string `json:"participant,omitempty"`
	UETR        string `json:"uetr,omitempty"`
	// Probability is the chance a matching submission is hit; 0 means 1.
	Probability float64 `json:"probability,omitempty"`
	// Remaining is how many more times the rule may apply; 0 is unlimited.
	// Set times to a positive number to make a one-shot fault.
	Remaining int      `json:"remaining,omitempty"`
	Delay     Duration `json:"delay,omitempty"`
	Jitter    Duration `json:"jitter,omitempty"`
	Code      string   `json:"code,omitempty"`   // fail: the reason code
	Settle    *bool    `json:"settle,omitempty"` // timeout: settle silently, default true

	oneShot bool // installed with a count; removed when spent
}

func (r Rule) validate() error {
	switch {
	case !r.Mode.valid():
		return fmt.Errorf("unknown fault mode %q", r.Mode)
	case r.Probability < 0 || r.Probability > 1:
		return fmt.Errorf("probability must be between 0 and 1")
	case r.Remaining < 0 || r.Delay < 0 || r.Jitter < 0:
		return fmt.Errorf("remaining, delay and jitter cannot be negative")
	case r.Code != "" && !reasonRE.MatchString(r.Code):
		return fmt.Errorf("code must be 2 to 4 upper-case letters or digits")
	case r.Participant != "" && !testBICRE.MatchString(r.Participant):
		return fmt.Errorf("participant must be a test-and-training BIC")
	}
	return nil
}

// plan is what the rail will do to one submission.
type plan struct {
	delay       time.Duration
	drop        bool
	timeout     bool
	timeoutHold bool // timeout with settle=false: never processed at all
	failCode    string
	duplicate   bool
	outOfOrder  bool
	late        bool
	lateDelay   time.Duration
}

func (p plan) modes() []Mode {
	var m []Mode
	add := func(on bool, mode Mode) {
		if on {
			m = append(m, mode)
		}
	}
	add(p.delay > 0, ModeDelay)
	add(p.drop, ModeDrop)
	add(p.timeout, ModeTimeout)
	add(p.failCode != "", ModeFail)
	add(p.duplicate, ModeDuplicate)
	add(p.outOfOrder, ModeOutOfOrder)
	add(p.late, ModeLateACSC)
	return m
}

// defaultLate is how late a late ACSC is when its rule gives no delay.
const defaultLate = 2 * time.Second

// parseHeader reads the per-request fault header: comma-separated
// "mode" or "mode:arg" items, where arg is a duration for delay and
// late_acsc and a reason code for fail. Header faults always apply.
func parseHeader(h string) ([]Rule, error) {
	var rules []Rule
	for _, item := range strings.Split(h, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, arg, _ := strings.Cut(item, ":")
		r := Rule{Mode: Mode(name)}
		switch r.Mode {
		case ModeDelay, ModeLateACSC:
			if arg != "" {
				d, err := time.ParseDuration(arg)
				if err != nil {
					return nil, fmt.Errorf("fault %q: bad duration", name)
				}
				r.Delay = Duration(d)
			}
		case ModeFail:
			r.Code = arg
		default:
			if arg != "" {
				return nil, fmt.Errorf("fault %q takes no argument", name)
			}
		}
		if err := r.validate(); err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// Counters is what faults have landed.
type Counters struct {
	// Applied counts by mode.
	Applied map[Mode]int `json:"applied"`
	// ByParticipant counts by sender BIC and mode.
	ByParticipant map[string]map[Mode]int `json:"by_participant"`
}

// faults holds the rules and counters. The Rail's mutex guards it, and its
// random source.
type faults struct {
	rules   []*Rule
	nextID  int
	applied map[Mode]int
	by      map[string]map[Mode]int
}

func newFaults() *faults {
	return &faults{nextID: 1, applied: map[Mode]int{}, by: map[string]map[Mode]int{}}
}

func (f *faults) add(r Rule) (Rule, error) {
	if err := r.validate(); err != nil {
		return Rule{}, err
	}
	r.ID = f.nextID
	r.oneShot = r.Remaining > 0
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

func (f *faults) counters() Counters {
	c := Counters{Applied: map[Mode]int{}, ByParticipant: map[string]map[Mode]int{}}
	for m, n := range f.applied {
		c.Applied[m] = n
	}
	for p, mm := range f.by {
		c.ByParticipant[p] = map[Mode]int{}
		for m, n := range mm {
			c.ByParticipant[p][m] = n
		}
	}
	return c
}

// decide builds the plan for one submission from the stored rules plus the
// request's own. It draws from rng in a fixed order (rules in installation
// order), so the same seed and the same sequence of submissions repeat. The
// effective modes, after conflicts are resolved, are counted.
func (f *faults) decide(rng *rand.Rand, sender, uetr string, extra []Rule) plan {
	var p plan
	apply := func(r *Rule, counted bool) {
		if r.Participant != "" && bic8(r.Participant) != sender {
			return
		}
		if r.UETR != "" && r.UETR != uetr {
			return
		}
		if r.Probability > 0 && r.Probability < 1 && rng.Float64() >= r.Probability {
			return
		}
		if counted && r.Remaining > 0 {
			r.Remaining--
		}
		switch r.Mode {
		case ModeDelay:
			d := time.Duration(r.Delay)
			if j := time.Duration(r.Jitter); j > 0 {
				d += time.Duration(rng.Int63n(int64(j) + 1))
			}
			p.delay += d
		case ModeTimeout:
			p.timeout = true
			if r.Settle != nil && !*r.Settle {
				p.timeoutHold = true
			}
		case ModeFail:
			p.failCode = r.Code
			if p.failCode == "" {
				p.failCode = ReasonDefaultReject
			}
		case ModeDuplicate:
			p.duplicate = true
		case ModeOutOfOrder:
			p.outOfOrder = true
		case ModeDrop:
			p.drop = true
		case ModeLateACSC:
			p.late = true
			p.lateDelay = time.Duration(r.Delay)
			if p.lateDelay == 0 {
				p.lateDelay = defaultLate
			}
		}
	}
	for _, r := range f.rules {
		apply(r, true)
	}
	for i := range extra {
		apply(&extra[i], false)
	}
	f.expire()

	// Conflicts: a dropped transfer is never answered; a timed-out one gets
	// no callbacks; a rejected one is not settled, so no late ACSC.
	switch {
	case p.drop:
		p.timeout, p.timeoutHold, p.failCode = false, false, ""
		p.duplicate, p.outOfOrder, p.late = false, false, false
	case p.timeout:
		p.failCode = ""
		p.duplicate, p.outOfOrder, p.late = false, false, false
	case p.failCode != "":
		p.late = false
	}
	for _, m := range p.modes() {
		f.applied[m]++
		if f.by[sender] == nil {
			f.by[sender] = map[Mode]int{}
		}
		f.by[sender][m]++
	}
	return p
}

// expire removes one-shot rules that have used up their count. A rule is
// one-shot when it was installed with Remaining > 0; it is removed when the
// count reaches zero after being decremented.
func (f *faults) expire() {
	kept := f.rules[:0]
	for _, r := range f.rules {
		if r.Remaining == 0 && r.oneShot {
			continue
		}
		kept = append(kept, r)
	}
	f.rules = kept
}
