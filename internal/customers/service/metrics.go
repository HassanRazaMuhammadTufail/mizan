package service

import (
	"expvar"
	"sync"
)

// OriginatorMetricsName is the expvar name cmd/customers publishes the
// originator read counters under, served at /debug/vars.
const OriginatorMetricsName = "customers_originator_reads"

// GetPaymentOriginator outcomes counted by OriginatorMetrics.
const (
	// OriginatorReadDisclosed counts answers that returned a name and IBAN.
	OriginatorReadDisclosed = "disclosed"
	// OriginatorReadRefused counts refusals of every cause, the actor
	// mismatch included. Calls refused by validation or policy, and store
	// failures, are not counted (nothing was answered).
	OriginatorReadRefused = "refused"
)

// AccountResolutionMetricsName is the expvar name cmd/customers publishes the
// ResolveAccount counters under, served at /debug/vars.
const AccountResolutionMetricsName = "customers_account_resolutions"

// ResolveAccount outcomes counted by AccountResolutionMetrics. Calls refused
// by validation or policy, and store failures, are not counted.
const (
	// AccountResolved counts answers that named an account.
	AccountResolved = "resolved"
	// AccountNotFound counts IBANs no account has: what a caller trying
	// account numbers mostly gets.
	AccountNotFound = "not_found"
)

// outcomeCounters counts answers by outcome in an expvar map.
type outcomeCounters struct {
	m    *expvar.Map
	once sync.Once
}

func newOutcomeCounters(outcomes ...string) outcomeCounters {
	m := new(expvar.Map).Init()
	for _, o := range outcomes {
		m.Add(o, 0)
	}
	return outcomeCounters{m: m}
}

// Publish registers the counters with expvar under name. Only the first
// call has an effect; expvar panics on a duplicate name, so publish each
// name once per process.
func (c *outcomeCounters) Publish(name string) {
	c.once.Do(func() { expvar.Publish(name, c.m) })
}

// Get returns a counter, 0 if unknown.
func (c *outcomeCounters) Get(outcome string) int64 {
	if v, ok := c.m.Get(outcome).(*expvar.Int); ok {
		return v.Value()
	}
	return 0
}

func (c *outcomeCounters) add(outcome string) { c.m.Add(outcome, 1) }

// OriginatorMetrics counts GetPaymentOriginator outcomes (issue #169,
// residual risk), as an expvar map like the ledger workers' metrics: no
// metrics pipeline, read from /debug/vars. The alert rule on it is in
// docs/runbooks/services.md, "Originator reads".
type OriginatorMetrics struct{ outcomeCounters }

// NewOriginatorMetrics returns zeroed, unpublished counters.
func NewOriginatorMetrics() *OriginatorMetrics {
	return &OriginatorMetrics{newOutcomeCounters(OriginatorReadDisclosed, OriginatorReadRefused)}
}

// OriginatorMetrics returns the service's originator read counters.
func (s *Service) OriginatorMetrics() *OriginatorMetrics { return s.originatorMetrics }

// AccountResolutionMetrics counts ResolveAccount outcomes: whoever holds the
// payments certificate could try IBANs one by one, and the counters are how
// that is noticed. The alert rule is in docs/runbooks/services.md, "Account
// lookups by IBAN".
type AccountResolutionMetrics struct{ outcomeCounters }

// NewAccountResolutionMetrics returns zeroed, unpublished counters.
func NewAccountResolutionMetrics() *AccountResolutionMetrics {
	return &AccountResolutionMetrics{newOutcomeCounters(AccountResolved, AccountNotFound)}
}

// AccountResolutionMetrics returns the service's ResolveAccount counters.
func (s *Service) AccountResolutionMetrics() *AccountResolutionMetrics { return s.accountMetrics }
