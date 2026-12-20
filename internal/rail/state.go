package rail

import "fmt"

// State is where a transfer is in the rail's lifecycle.
//
//	received -> settled      (ACSC, final)
//	received -> rejected     (RJCT, final)
//	received -> dropped      (accepted, then never settled)
//	dropped  -> received     (the sender resubmitted the UETR)
//
// Settled and rejected are terminal: a UETR never leaves them. A return does
// not change the state; it is a separate fact on the transfer.
type State string

// States of a transfer.
const (
	StateReceived State = "received"
	StateSettled  State = "settled"
	StateRejected State = "rejected"
	StateDropped  State = "dropped"
)

var transitions = map[State][]State{
	StateReceived: {StateSettled, StateRejected, StateDropped},
	StateDropped:  {StateReceived},
}

// Final reports whether the outcome is decided for good.
func (s State) Final() bool { return s == StateSettled || s == StateRejected }

// transition checks that from may move to to.
func transition(from, to State) error {
	for _, t := range transitions[from] {
		if t == to {
			return nil
		}
	}
	return fmt.Errorf("rail: transfer cannot go from %s to %s", from, to)
}
