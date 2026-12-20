package rules_test

import (
	"testing"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules/synthsrc"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// BenchmarkEngine replays a 2000-customer, 90-day synthetic stream.
func BenchmarkEngine(b *testing.B) {
	ds, err := synth.Generate(synth.Config{Seed: 7, Customers: 2000, Days: 90})
	if err != nil {
		b.Fatal(err)
	}
	events, err := synthsrc.Events(ds)
	if err != nil {
		b.Fatal(err)
	}
	cfg := rules.DefaultConfig()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eng, err := rules.New(cfg)
		if err != nil {
			b.Fatal(err)
		}
		for j := range events {
			if _, err := eng.Process(events[j]); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportMetric(float64(len(events))*float64(b.N)/b.Elapsed().Seconds(), "events/s")
}
