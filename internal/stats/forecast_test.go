package stats

import (
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestForecast(t *testing.T) {
	tests := []struct {
		name    string
		points  []domain.MetricPoint
		limit   float64
		rising  bool
		wantOK  bool
		wantETA time.Duration
	}{
		{"rising towards limit", pts(time.Hour, 50, 51, 52, 53), 90, true, true, 37 * time.Hour},
		{"falling towards limit", pts(time.Hour, 100, 90, 80, 70), 0, false, true, 7 * time.Hour},
		{"flat", pts(time.Hour, 50, 50, 50), 90, true, false, 0},
		{"flat falling", pts(time.Hour, 50, 50, 50), 0, false, false, 0},
		{"diverging", pts(time.Hour, 50, 49, 48), 90, true, false, 0},
		{"rising but falling wanted", pts(time.Hour, 50, 51, 52), 0, false, false, 0},
		{"falling but rising wanted", pts(time.Hour, 100, 90, 80), 200, true, false, 0},
		{"already past", pts(time.Hour, 91, 92, 93), 90, true, false, 0},
		{"already below", pts(time.Hour, 9, 8, 7), 10, false, false, 0},
		{"at limit", pts(time.Hour, 88, 89, 90), 90, true, true, 0},
		{"at limit wrong direction", pts(time.Hour, 92, 91, 90), 90, true, false, 0},
		{"no points", nil, 90, true, false, 0},
		{"single point", pts(time.Hour, 50), 90, true, false, 0},
		{"same timestamp", []domain.MetricPoint{{At: t0, Value: 1}, {At: t0, Value: 2}}, 90, true, false, 0},
		{"too far", pts(time.Hour, 0, 1e-12), 1e9, true, false, 0},
		{"unordered input", []domain.MetricPoint{
			{At: t0.Add(2 * time.Hour), Value: 52},
			{At: t0, Value: 50},
			{At: t0.Add(3 * time.Hour), Value: 53},
			{At: t0.Add(time.Hour), Value: 51},
		}, 90, true, true, 37 * time.Hour},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eta, ok := Forecast(tc.points, tc.limit, tc.rising)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (eta %v)", ok, tc.wantOK, eta)
			}
			if d := eta - tc.wantETA; d > time.Second || d < -time.Second {
				t.Fatalf("eta = %v, want %v", eta, tc.wantETA)
			}
		})
	}
}

// The ETA comes from the fitted line, not from the last raw value.
func TestForecastNoisy(t *testing.T) {
	// ~+1/h with noise; expect roughly 30-40h to go from ~57 to 90.
	eta, ok := Forecast(pts(time.Hour, 50, 51.5, 51.8, 53.2, 54, 54.9, 56.1, 57), 90, true)
	if !ok || eta < 30*time.Hour || eta > 40*time.Hour {
		t.Fatalf("eta = %v ok = %v", eta, ok)
	}
}

func BenchmarkForecast(b *testing.B) {
	p := make([]domain.MetricPoint, 72) // 6h of 5m points
	for i := range p {
		p[i] = domain.MetricPoint{At: t0.Add(time.Duration(i) * 5 * time.Minute), Value: 50 + float64(i)*0.1}
	}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = Forecast(p, 90, true)
	}
}
