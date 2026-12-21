package eod

import (
	"errors"
	"strings"
	"time"
)

var (
	// ErrLeaseHeld is returned by Run when another orchestrator holds the
	// lease on the business date.
	ErrLeaseHeld = errors.New("eod: another orchestrator holds the lease for this business date")
	// ErrLeaseLost is returned when this orchestrator's lease expired or was
	// taken over while it ran. Nothing more is written; the next run resumes.
	ErrLeaseLost = errors.New("eod: lease lost")
	// ErrIncomplete is returned by Run when some step is not done at the end.
	ErrIncomplete = errors.New("eod: end of day is not complete")
	// ErrRunInProgress is returned by the operator commands while a run holds
	// the lease on the date.
	ErrRunInProgress = errors.New("eod: a run holds the lease for this business date; wait for it or let the lease expire")
	// ErrUnknownStep is returned for a step that is not in the date's log.
	ErrUnknownStep = errors.New("eod: no such step for this business date")
	// ErrBadRequest is an invalid operator request (actor, reason, date).
	ErrBadRequest = errors.New("eod: invalid request")
)

// permanentError marks a failure that retrying will not fix.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marks err as permanent: the step is not retried, it is recorded
// as failed and its dependents do not run until an operator reruns it or
// marks it done. Any other error is transient and retried with backoff.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err}
}

// IsPermanent reports whether err was marked with Permanent.
func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// notYetError says the step cannot finish yet, for a reason that time fixes
// (the ledger has not closed the day, the month is not over in Dubai).
type notYetError struct {
	reason string
	after  time.Duration
}

func (e *notYetError) Error() string { return "not yet: " + e.reason }

// NotYet says the step is waiting for something outside it. The orchestrator
// checks again after the given interval; waiting is not a failed attempt,
// but is bounded by Options.MaxWait.
func NotYet(reason string, after time.Duration) error {
	return &notYetError{reason: reason, after: after}
}

func asNotYet(err error) (*notYetError, bool) {
	var n *notYetError
	ok := errors.As(err, &n)
	return n, ok
}

// NotBuiltPrefix starts the outcome of a step that stands in for work that
// does not exist yet. Such a step is "done" in the DAG, so its dependents
// run, and the report lists it as a gap. It is never silent.
const NotBuiltPrefix = "NOT BUILT: "

// NotBuilt is the outcome text of a placeholder step.
func NotBuilt(what string) string { return NotBuiltPrefix + what }

// IsNotBuilt reports whether an outcome came from a placeholder step.
func IsNotBuilt(outcome string) bool { return strings.HasPrefix(outcome, NotBuiltPrefix) }
