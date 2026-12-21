package stats

import (
	"math"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

var t0 = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

func pts(step time.Duration, values ...float64) []domain.MetricPoint {
	out := make([]domain.MetricPoint, len(values))
	for i, v := range values {
		out[i] = domain.MetricPoint{At: t0.Add(time.Duration(i) * step), Value: v}
	}
	return out
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }

func TestLinearFit(t *testing.T) {
	tests := []struct {
		name             string
		points           []domain.MetricPoint
		wantOK           bool
		slope, intercept float64
	}{
		{"flat", pts(time.Minute, 5, 5, 5, 5), true, 0, 5},
		{"rising", pts(time.Second, 10, 12, 14, 16), true, 2, 10},
		{"falling", pts(time.Hour, 100, 90, 80), true, -10.0 / 3600, 100},
		{"unordered", []domain.MetricPoint{
			{At: t0.Add(2 * time.Second), Value: 14},
			{At: t0, Value: 10},
			{At: t0.Add(time.Second), Value: 12},
		}, true, 2, 10},
		{"skips NaN and Inf", append(pts(time.Second, 1, 2, 3),
			domain.MetricPoint{At: t0.Add(10 * time.Second), Value: math.NaN()},
			domain.MetricPoint{At: t0.Add(11 * time.Second), Value: math.Inf(1)}), true, 1, 1},
		{"no points", nil, false, 0, 0},
		{"one point", pts(time.Second, 7), false, 0, 0},
		{"one usable point", append(pts(time.Second, 7), domain.MetricPoint{At: t0.Add(time.Second), Value: math.NaN()}), false, 0, 0},
		{"identical timestamps", []domain.MetricPoint{{At: t0, Value: 1}, {At: t0, Value: 2}, {At: t0, Value: 3}}, false, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			slope, icpt, ok := LinearFit(tc.points)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !near(slope, tc.slope) || !near(icpt, tc.intercept) {
				t.Fatalf("slope, intercept = %v, %v; want %v, %v", slope, icpt, tc.slope, tc.intercept)
			}
		})
	}
}
