package worker

import (
	"expvar"
	"sort"
	"sync"
)

// Metrics are the workers' counters and gauges, as an expvar map so they
// need no extra dependency. Keys are "<job>.<metric>":
//
//	<job>.runs, <job>.errors                 counters, every job
//	<job>.last_success_unix, last_error_unix gauges (Unix seconds)
//	hold-expiry.holds_expired                counter
//	balance-deltas.accounts_updated          counter
//	balance-deltas.queue_depth               gauge: rows waiting in ledger.balance_deltas
//	day-close.days_closed, seals_signed      counters
//	day-close.open_business_date             gauge: YYYYMMDD of the open day
//
// A new Metrics is not published; call Publish once per process to expose
// it at /debug/vars under a name.
type Metrics struct {
	m    *expvar.Map
	once sync.Once
}

// NewMetrics returns an empty, unpublished set.
func NewMetrics() *Metrics {
	return &Metrics{m: new(expvar.Map).Init()}
}

// Publish registers the metrics with expvar under name. Only the first call
// has an effect. expvar panics on a duplicate name, so publish each name once
// per process.
func (m *Metrics) Publish(name string) {
	m.once.Do(func() { expvar.Publish(name, m.m) })
}

// Var is the expvar value, for a caller that serves it some other way.
func (m *Metrics) Var() expvar.Var { return m.m }

// Get returns the value of "<job>.<metric>", 0 if never set.
func (m *Metrics) Get(job, metric string) int64 {
	if v, ok := m.m.Get(job + "." + metric).(*expvar.Int); ok {
		return v.Value()
	}
	return 0
}

// Snapshot returns every metric, for logs and tests.
func (m *Metrics) Snapshot() map[string]int64 {
	out := map[string]int64{}
	m.m.Do(func(kv expvar.KeyValue) {
		if v, ok := kv.Value.(*expvar.Int); ok {
			out[kv.Key] = v.Value()
		}
	})
	return out
}

// Keys returns the metric names set so far, sorted.
func (m *Metrics) Keys() []string {
	var ks []string
	m.m.Do(func(kv expvar.KeyValue) { ks = append(ks, kv.Key) })
	sort.Strings(ks)
	return ks
}

func (m *Metrics) add(job, metric string, delta int64) { m.m.Add(job+"."+metric, delta) }

func (m *Metrics) set(job, metric string, v int64) {
	key := job + "." + metric
	if i, ok := m.m.Get(key).(*expvar.Int); ok {
		i.Set(v)
		return
	}
	i := new(expvar.Int)
	i.Set(v)
	// Two setters may race to create the key; both store an Int, the later
	// one wins, which is what a gauge wants.
	m.m.Set(key, i)
}
