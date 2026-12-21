package notify

import (
	"testing"
	"time"
)

// BenchmarkSlopePerDay measures the per-series trend fit of the morning
// report (7 days of hourly points).
func BenchmarkSlopePerDay(b *testing.B) {
	pts := linear(time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC), 168, time.Hour, 40, 1)
	b.ReportAllocs()
	for b.Loop() {
		_, _ = SlopePerDay(pts)
	}
}
