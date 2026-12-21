package storage

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuf) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func openLogged(t *testing.T) (*SQLite, *syncBuf) {
	t.Helper()
	s, buf := openLoggedAt(t, filepath.Join(t.TempDir(), "tw.db"))
	t.Cleanup(func() { _ = s.Close() })
	return s, buf
}

func openLoggedAt(t *testing.T, path string) (*SQLite, *syncBuf) {
	t.Helper()
	buf := &syncBuf{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, err := Open(context.Background(), path, logger)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, buf
}

// saveMinutes stores one sample per minute in [from, to).
func saveMinutes(t *testing.T, s *SQLite, from, to time.Time) {
	t.Helper()
	var ms []domain.Metric
	for at := from; at.Before(to); at = at.Add(time.Minute) {
		ms = append(ms, metric("h", "cpu", 1, at, nil))
	}
	save(t, s, domain.CollectResult{Target: "h", At: from, Metrics: ms})
}

func countLines(s, substr string) int {
	n := 0
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, substr) {
			n++
		}
	}
	return n
}

// A single maintenance tick with the clock a year ahead used to push the
// watermarks into the future, after which every rollup returned early until
// real time caught up: no 5m/1h buckets for the data stored after the clock
// was corrected. The watermark is now clamped back (logged at Error once per
// level) and the gap is re-aggregated.
func TestRollupRecoversFromForwardClockJump(t *testing.T) {
	s, logs := openLogged(t)
	ctx := context.Background()

	// One hour of normal operation, rolled up every 5 minutes.
	for at := t0; at.Before(t0.Add(time.Hour)); at = at.Add(5 * time.Minute) {
		saveMinutes(t, s, at, at.Add(5*time.Minute))
		if err := s.Rollup(ctx, at.Add(5*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	// The clock jumps one year ahead for one tick...
	if err := s.Rollup(ctx, t0.Add(time.Hour).Add(365*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// ...and is corrected. 30 minutes (longer than the re-roll window) pass
	// before the next tick, then two more hours of normal operation.
	saveMinutes(t, s, t0.Add(time.Hour), t0.Add(90*time.Minute))
	end := t0.Add(3 * time.Hour)
	for at := t0.Add(90 * time.Minute); at.Before(end); at = at.Add(5 * time.Minute) {
		if err := s.Rollup(ctx, at); err != nil {
			t.Fatal(err)
		}
		saveMinutes(t, s, at, at.Add(5*time.Minute))
	}
	if err := s.Rollup(ctx, end); err != nil {
		t.Fatal(err)
	}

	p5, err := s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, t0, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(p5) != 36 { // 10:00 .. 12:55, no gap
		t.Fatalf("5m buckets after clock jump = %d, want 36", len(p5))
	}
	for i, p := range p5 {
		if want := t0.Add(time.Duration(i) * 5 * time.Minute); !p.At.Equal(want) || p.Count != 5 {
			t.Fatalf("5m bucket %d = %+v, want at %v with 5 samples", i, p, want)
		}
	}
	p1, err := s.MetricSeries(ctx, "h", "cpu", domain.Gran1h, t0, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(p1) != 3 || p1[2].Count != 60 {
		t.Fatalf("1h buckets after clock jump = %+v, want 3 full hours", p1)
	}
	if w := watermark(t, s, watermark5m); w != ms(end) {
		t.Errorf("5m watermark = %v, want %v", fromMS(w), end)
	}
	out := logs.String()
	msg := "rollup watermark is in the future; clock moved backwards?"
	if n := countLines(out, msg); n != 2 { // once per level, not once per tick
		t.Errorf("clamp logged %d times, want 2 (5m and 1h):\n%s", n, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, msg) && !strings.Contains(l, "level=ERROR") {
			t.Errorf("clamp not logged at Error: %s", l)
		}
	}
}

// Raw retention must never pass the rollup watermark. A watermark in the
// future (left by a tick whose clock was ahead, with no Rollup since) no
// longer says what was rolled up, so raw rows are kept until Rollup has
// reset it; they then get rolled up before they are deleted.
func TestRetentionKeepsRawBehindFutureWatermark(t *testing.T) {
	s, logs := openLogged(t)
	ctx := context.Background()
	saveMinutes(t, s, t0, t0.Add(time.Hour))
	if err := s.Rollup(ctx, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.Rollup(ctx, t0.Add(400*24*time.Hour)); err != nil { // clock ahead
		t.Fatal(err)
	}
	// Clock back: an hour of data that has not been rolled up.
	saveMinutes(t, s, t0.Add(time.Hour), t0.Add(2*time.Hour))
	before := count(t, s, "metrics_raw")

	now := t0.Add(51 * time.Hour) // every raw row is past the 48h raw retention
	ret := domain.Retention{Raw: 48 * time.Hour, Rollup5m: 15 * 24 * time.Hour, Rollup1h: 90 * 24 * time.Hour}
	if err := s.ApplyRetention(ctx, now, ret); err != nil {
		t.Fatal(err)
	}
	if got := count(t, s, "metrics_raw"); got != before {
		t.Fatalf("retention deleted %d raw rows behind a future watermark", before-got)
	}
	if !strings.Contains(logs.String(), "retention skipped: rollup watermark is in the future") {
		t.Errorf("missing retention skip log:\n%s", logs.String())
	}

	// The next maintenance tick rolls the second hour up, then retention may
	// delete the raw rows.
	if err := s.Rollup(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyRetention(ctx, now, ret); err != nil {
		t.Fatal(err)
	}
	p5, err := s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, t0, t0.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(p5) != 24 {
		t.Fatalf("5m buckets = %d, want 24 (both hours rolled up)", len(p5))
	}
	if got := count(t, s, "metrics_raw"); got != 0 {
		t.Errorf("raw rows after rollup + retention = %d, want 0", got)
	}
}

// A normal tick with an older clock than the last (no future watermark beyond
// the current bucket) must not log or rewind anything.
func TestRollupNoClampOnNormalTicks(t *testing.T) {
	s, logs := openLogged(t)
	ctx := context.Background()
	saveMinutes(t, s, t0, t0.Add(time.Hour))
	for _, now := range []time.Time{t0.Add(30 * time.Minute), t0.Add(32 * time.Minute), t0.Add(time.Hour)} {
		if err := s.Rollup(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(logs.String(), "in the future") {
		t.Errorf("unexpected clamp log:\n%s", logs.String())
	}
}

func TestWritesNothing(t *testing.T) {
	up := true
	cases := []struct {
		r    domain.CollectResult
		want bool
	}{
		{domain.CollectResult{Target: "h"}, true},
		{domain.CollectResult{Target: "h", Up: &up}, false},
		{domain.CollectResult{Metrics: []domain.Metric{metric("h", "cpu", 1, t0, nil)}}, false},
		{domain.CollectResult{Changes: []domain.ChangeEvent{{Target: "h"}}}, false},
		{domain.CollectResult{Logs: make([]domain.LogEvent, 1)}, false},
	}
	for i, c := range cases {
		if got := WritesNothing(c.r); got != c.want {
			t.Errorf("case %d: WritesNothing = %v, want %v", i, got, c.want)
		}
	}
	// SaveResult agrees: an empty result leaves the database untouched.
	s := openTest(t)
	if err := s.SaveResult(context.Background(), domain.CollectResult{Target: "h", At: t0}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "series"); n != 0 {
		t.Errorf("empty result created %d series", n)
	}
}
