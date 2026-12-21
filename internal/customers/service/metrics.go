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

// OriginatorMetrics counts GetPaymentOriginator outcomes (issue #169,
// residual risk), as an expvar map like the ledger workers' metrics: no
// metrics pipeline, read from /debug/vars. The alert rule on it is in
// docs/runbooks/services.md, "Originator reads".
type OriginatorMetrics struct {
	m    *expvar.Map
	once sync.Once
}

// NewOriginatorMetrics returns zeroed, unpublished counters.
func NewOriginatorMetrics() *OriginatorMetrics {
	m := new(expvar.Map).Init()
	m.Add(OriginatorReadDisclosed, 0)
	m.Add(OriginatorReadRefused, 0)
	return &OriginatorMetrics{m: m}
}

// Publish registers the counters with expvar under name. Only the first
// call has an effect; expvar panics on a duplicate name, so publish each
// name once per process.
func (m *OriginatorMetrics) Publish(name string) {
	m.once.Do(func() { expvar.Publish(name, m.m) })
}

// Get returns a counter, 0 if unknown.
func (m *OriginatorMetrics) Get(outcome string) int64 {
	if v, ok := m.m.Get(outcome).(*expvar.Int); ok {
		return v.Value()
	}
	return 0
}

func (m *OriginatorMetrics) add(outcome string) { m.m.Add(outcome, 1) }

// OriginatorMetrics returns the service's originator read counters.
func (s *Service) OriginatorMetrics() *OriginatorMetrics { return s.originatorMetrics }
