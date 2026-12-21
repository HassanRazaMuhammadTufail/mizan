package fraud

import (
	"context"
	"sort"
	"testing"
	"time"
)

// benchHistory is a busy customer: 200 activities in the last 24h (well above
// what an ordinary customer has), so Since returns a full look-back.
func benchHistory() *MemoryHistory {
	h := NewMemoryHistory()
	for i := 0; i < 200; i++ {
		h.Add(custID, outPay(time.Duration(i)*7*time.Minute, int64(100+i)*aed, oldPayee, 300*day))
	}
	h.Add(custID, Activity{At: t0.Add(-400 * day)})
	return h
}

// BenchmarkDecide measures one decision in process, history included (an
// in-memory History; the store query is outside this budget and is measured
// by payments). It reports p50 and p99 per decision.
func BenchmarkDecide(b *testing.B) {
	e, err := New(DefaultConfig(), benchHistory())
	if err != nil {
		b.Fatal(err)
	}
	_, p := takeover()
	p.BalanceMinor = 12000 * aed // the dormant rule reads LastBefore too
	ctx := context.Background()
	lat := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := time.Now()
		if _, err := e.Decide(ctx, p); err != nil {
			b.Fatal(err)
		}
		lat = append(lat, time.Since(s))
	}
	b.StopTimer()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	b.ReportMetric(float64(lat[len(lat)/2].Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(lat[len(lat)*99/100].Nanoseconds()), "p99-ns")
}

// TestLatencyBudget fails if p99 over 2000 decisions exceeds 5 ms, with
// the race detector on. It is a guard, not the measurement (see the benchmark).
func TestLatencyBudget(t *testing.T) {
	e, err := New(DefaultConfig(), benchHistory())
	if err != nil {
		t.Fatal(err)
	}
	_, p := takeover()
	p.BalanceMinor = 12000 * aed
	lat := make([]time.Duration, 2000)
	for i := range lat {
		s := time.Now()
		if _, err := e.Decide(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		lat[i] = time.Since(s)
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	if p99 := lat[len(lat)*99/100]; p99 > 5*time.Millisecond {
		t.Fatalf("p99 %s over the 5 ms budget", p99)
	}
}
