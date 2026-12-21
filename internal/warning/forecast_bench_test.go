package warning

import (
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/rule"
	"github.com/Devterse/TerseWatch/internal/stats"
)

// BenchmarkForecastSeries measures one series forecast of a check round
// (6h of 5m points).
func BenchmarkForecastSeries(b *testing.B) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pts := make([]domain.MetricPoint, 72) // 6h of 5m points
	for i := range pts {
		pts[i] = domain.MetricPoint{At: t0.Add(time.Duration(i) * 5 * time.Minute), Value: 50 + float64(i)*0.1}
	}
	r := config.Rule{Op: ">", Value: 90}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = stats.Forecast(pts, r.Value, rule.Rising(r))
	}
}
