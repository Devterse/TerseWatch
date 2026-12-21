// Package stats holds small numeric helpers shared across packages.
package stats

import (
	"math"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// LinearFit fits value = intercept + slope*x by ordinary least squares, where
// x is the number of seconds since the earliest point's timestamp (point
// order does not matter). intercept is therefore the fitted value at the
// earliest timestamp, and slopePerSec is in value units per second.
//
// Points with a NaN or infinite value are skipped. ok is false with fewer
// than 2 usable points or when every usable point has the same timestamp.
func LinearFit(points []domain.MetricPoint) (slopePerSec, intercept float64, ok bool) {
	if len(points) < 2 {
		return 0, 0, false
	}
	ref := points[0].At
	for _, p := range points[1:] {
		if p.At.Before(ref) {
			ref = p.At
		}
	}
	var n, sx, sy, sxx, sxy float64
	for _, p := range points {
		if math.IsNaN(p.Value) || math.IsInf(p.Value, 0) {
			continue
		}
		x := p.At.Sub(ref).Seconds()
		n++
		sx += x
		sy += p.Value
		sxx += x * x
		sxy += x * p.Value
	}
	den := n*sxx - sx*sx
	if n < 2 || den == 0 {
		return 0, 0, false
	}
	slopePerSec = (n*sxy - sx*sy) / den
	intercept = (sy - slopePerSec*sx) / n
	return slopePerSec, intercept, true
}

// maxForecast caps ETAs so the duration cannot overflow.
const maxForecast = 100 * 365 * 24 * time.Hour

// Forecast is the one trend-forecast model used by the real-time early
// warnings and the morning report. It fits value = a + b*t by least squares
// over points (LinearFit; order does not matter) and returns how long after
// the latest point the fitted line reaches limit.
//
// rising selects the direction the rule cares about: true for a value
// growing towards limit (e.g. disk used % towards 90), false for one
// falling towards it (e.g. free bytes towards 0). ok is false with too few
// points for a fit (fewer than 2 usable points or distinct timestamps), a
// flat trend or one moving in the other direction, a fitted value already
// past limit (callers check the current value for "already exceeded"), or an
// ETA beyond 100 years. A fitted value at the latest point equal to limit,
// with the trend in the right direction, gives eta 0.
func Forecast(points []domain.MetricPoint, limit float64, rising bool) (eta time.Duration, ok bool) {
	slope, intercept, ok := LinearFit(points) // per second, x from the earliest point
	if !ok || math.IsNaN(slope) || (rising && slope <= 0) || (!rising && slope >= 0) {
		return 0, false
	}
	ref, latest := points[0].At, points[0].At
	for _, p := range points[1:] {
		if p.At.Before(ref) {
			ref = p.At
		}
		if p.At.After(latest) {
			latest = p.At
		}
	}
	fitted := intercept + slope*latest.Sub(ref).Seconds()
	if math.Abs(fitted-limit) <= 1e-9*math.Max(1, math.Abs(limit)) {
		return 0, true
	}
	secs := (limit - fitted) / slope
	if math.IsNaN(secs) || secs < 0 || secs > maxForecast.Seconds() {
		return 0, false
	}
	return time.Duration(secs * float64(time.Second)), true
}
