// Package fraud makes the synchronous pre-payment fraud decision: before a
// payment is held or posted, payments calls Decide with a PaymentContext and
// gets back Allow, StepUp, Review (hold for review) or Block, with the reason
// codes that produced it.
//
// It differs from internal/aml/rules in one way that shapes everything here:
// AML is post-event monitoring over a stream and raises alerts for analysts
// later; fraud runs inside the payment request, before any money moves, so a
// decision must be fast (in-process evaluation well under 5 ms at p99), must
// fail in a defined way when its inputs are missing, and must be explainable to
// the customer support agent who sees the refusal.
//
// The rules are deterministic: the same context, history and config give the
// same decision, byte for byte. Time is the context's At, never the clock.
// Decisions carry rule ids, codes and numbers (amounts, counts, ages), never
// names, IBANs, device ids, countries or customer ids, so a decision can be
// logged and audited without personal data (ADR-007).
package fraud

import (
	"context"
	"time"
)

// Outcome is the decision for one payment. Higher values take precedence.
type Outcome uint8

// Outcomes, in increasing precedence.
const (
	// Allow: proceed.
	Allow Outcome = iota
	// StepUp: proceed only after the customer passes an extra authentication
	// for this payment (mocked here; see StepUpVerifier).
	StepUp
	// Review: record the payment and hold it for a fraud analyst; no money
	// moves until it is released.
	Review
	// Block: refuse the payment.
	Block
)

func (o Outcome) String() string {
	switch o {
	case Allow:
		return "allow"
	case StepUp:
		return "step_up"
	case Review:
		return "review"
	case Block:
		return "block"
	}
	return "unknown"
}

// Kind of payment.
type Kind uint8

// Kinds.
const (
	// Outbound to a saved payee at another bank.
	Outbound Kind = iota + 1
	// Internal transfer to another Mizan account (no payee).
	Internal
)

// Channels.
const (
	ChannelApp = "app"
	ChannelWeb = "web"
	ChannelAPI = "api"
)

// PaymentContext is everything the rules see about one payment at decision
// time. Amounts are minor units of Currency. Optional parts are pointers: nil
// means the signal is not available, and the rules that need it do not fire.
type PaymentContext struct {
	// PaymentID and CustomerID are opaque ids. They are used to query history
	// and are never copied into a Decision.
	PaymentID  string
	CustomerID string
	Kind       Kind
	Channel    string
	// At is the decision time (the payment's created_at). Rules never read the clock.
	At          time.Time
	AmountMinor int64
	Currency    string

	// Customer.
	CustomerSince time.Time // onboarding time; tenure = At - CustomerSince
	KYCTier       int       // 1..3
	// SingleLimitMinor is the customer's single-payment limit in force; 0 if
	// unknown (the near-limit rule then does not fire).
	SingleLimitMinor int64
	// BalanceMinor is the available balance of the debtor account before this
	// payment; 0 if unknown (the drain rule then does not fire).
	BalanceMinor int64

	// Payee is nil for internal transfers.
	Payee *Payee
	// Session is nil when the channel gives no device or location signal.
	Session *Session

	// StepUpPassed is true when the customer has passed step-up for this
	// payment (the retry after a StepUp decision). It satisfies StepUp reasons;
	// it never clears Review or Block.
	StepUpPassed bool
}

// Payee describes the saved beneficiary of an outbound payment.
type Payee struct {
	ID          string    // opaque; used to match history, never copied into a Decision
	CreatedAt   time.Time // set by the database
	AvailableAt time.Time // CreatedAt + cooling-off
	// FirstUse is true when the customer has never paid this payee (no
	// payment other than rejected or voided ones).
	FirstUse bool
}

// Session holds optional device and location signals of the request.
type Session struct {
	// DeviceFirstSeen is when this device was first seen for the customer;
	// zero if unknown.
	DeviceFirstSeen time.Time
	// Country and PrevCountry are ISO 3166 alpha-2 codes of the request's and
	// the previous session's network location; empty if unknown. They are
	// compared, never copied into a Decision.
	Country, PrevCountry string
	// PrevSessionAt is when the previous session was seen; zero if unknown.
	PrevSessionAt time.Time
}

// Activity is one earlier event on the customer's accounts, as History
// returns it. Rejected and voided payments are not activity.
type Activity struct {
	At          time.Time
	AmountMinor int64
	Outbound    bool // a payment or transfer out; false for money in
	// PayeeID and PayeeCreatedAt are set for outbound payments to a payee.
	PayeeID        string
	PayeeCreatedAt time.Time
}

// History is what the rules read about the past. payments implements it over
// its own tables (see docs/design/fraud-rules.md).
type History interface {
	// Since returns the customer's activity with since <= At < before, in any
	// order. It must exclude the payment being decided.
	Since(ctx context.Context, customerID string, since, before time.Time) ([]Activity, error)
	// LastBefore returns the time of the customer's latest activity strictly
	// before t, and false if there is none.
	LastBefore(ctx context.Context, customerID string, t time.Time) (time.Time, bool, error)
}

// Reason is one rule that fired.
type Reason struct {
	Rule    string  // rule id, e.g. "velocity"
	Code    string  // stable reason code, e.g. "FRAUD_VELOCITY"
	Outcome Outcome // what this rule asks for on its own
	// Satisfied is true for a StepUp reason when the payment carries a passed step-up.
	Satisfied bool
	// Detail holds numbers only ("count=5 window=1h0m0s"), never personal data.
	Detail string
}

// Decision is the result for one payment.
type Decision struct {
	Outcome Outcome
	// Reasons in rule evaluation order; empty for a clean Allow.
	Reasons []Reason
	// Escalated is true when several StepUp reasons together raised the
	// outcome to Review.
	Escalated bool
	// ConfigVersion fingerprints the thresholds used, for audit.
	ConfigVersion string
}

// Codes returns the reason codes in order.
func (d Decision) Codes() []string {
	out := make([]string, len(d.Reasons))
	for i, r := range d.Reasons {
		out[i] = r.Code
	}
	return out
}

// Decider is the interface payments calls.
type Decider interface {
	Decide(ctx context.Context, p PaymentContext) (Decision, error)
}
