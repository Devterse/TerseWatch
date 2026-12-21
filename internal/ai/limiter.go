package ai

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Errors returned when the analyzer refuses to call the API. Callers keep the
// rule-based alert and may show the error text to the user.
var (
	ErrRateLimited   = errors.New("ai: 시간당 AI 분석 호출 한도 초과")
	ErrIncidentLimit = errors.New("ai: 이 인시던트의 AI 분석 요청 한도 초과(1시간)")
	ErrBusy          = errors.New("ai: AI 분석 동시 실행 한도로 대기 중 취소됨")
)

// limiter enforces:
//   - a token bucket with capacity ratePerHour refilled at ratePerHour/hour
//     (so at most ~ratePerHour calls in a quiet-then-burst hour, and a steady
//     rate of ratePerHour per hour after that);
//   - a per-incident cap (perIncident calls in any rolling hour), which also
//     covers repeated /incident commands;
//   - a concurrency semaphore of maxConcurrent slots.
type limiter struct {
	now func() time.Time

	mu          sync.Mutex
	capacity    float64
	tokens      float64
	perSec      float64
	last        time.Time
	perIncident int
	byIncident  map[int64][]time.Time

	sem chan struct{}
}

func newLimiter(ratePerHour, maxConcurrent, perIncident int, now func() time.Time) *limiter {
	ratePerHour = max(ratePerHour, 1)
	maxConcurrent = max(maxConcurrent, 1)
	return &limiter{
		now:         now,
		capacity:    float64(ratePerHour),
		tokens:      float64(ratePerHour),
		perSec:      float64(ratePerHour) / 3600,
		last:        now(),
		perIncident: perIncident,
		byIncident:  map[int64][]time.Time{},
		sem:         make(chan struct{}, maxConcurrent),
	}
}

// allow takes one rate token for incidentID or returns a limit error.
func (l *limiter) allow(incidentID int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if el := now.Sub(l.last).Seconds(); el > 0 {
		l.tokens = min(l.capacity, l.tokens+el*l.perSec)
	}
	l.last = now

	// prune per-incident history
	cutoff := now.Add(-time.Hour)
	for id, ts := range l.byIncident {
		k := 0
		for _, t := range ts {
			if t.After(cutoff) {
				ts[k] = t
				k++
			}
		}
		if k == 0 {
			delete(l.byIncident, id)
		} else {
			l.byIncident[id] = ts[:k]
		}
	}
	if l.perIncident > 0 && len(l.byIncident[incidentID]) >= l.perIncident {
		return ErrIncidentLimit
	}
	if l.tokens < 1 {
		return ErrRateLimited
	}
	l.tokens--
	if l.perIncident > 0 {
		l.byIncident[incidentID] = append(l.byIncident[incidentID], now)
	}
	return nil
}

// acquire waits for a concurrency slot until ctx is done.
func (l *limiter) acquire(ctx context.Context) (release func(), err error) {
	select {
	case l.sem <- struct{}{}:
		return func() { <-l.sem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", ErrBusy, ctx.Err())
	}
}
