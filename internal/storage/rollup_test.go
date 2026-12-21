package storage

import (
	"context"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func watermark(t *testing.T, s *SQLite, name string) int64 {
	t.Helper()
	var w int64
	if err := s.r.QueryRowContext(context.Background(), `SELECT watermark FROM rollup_state WHERE name = ?`, name).Scan(&w); err != nil {
		t.Fatalf("watermark %s: %v", name, err)
	}
	return w
}

// ---------------------------------------------------------------------------
// Open / migrations
// ---------------------------------------------------------------------------

func TestRollupCorrectnessAndIdempotency(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	// 2 hours of 1-minute samples: value = minute index; plus a second series.
	base := t0 // 10:00, aligned
	var ms []domain.Metric
	for i := 0; i < 120; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		ms = append(ms, metric("h", "cpu", float64(i), at, nil))
		ms = append(ms, metric("h", "disk", 100, at, map[string]string{"path": "/"}))
	}
	save(t, s, domain.CollectResult{Target: "h", At: base, Metrics: ms})

	// now = 11:07 -> closed 5m buckets up to 11:05, closed hours up to 11:00.
	now := base.Add(67 * time.Minute)
	for i := 0; i < 3; i++ {
		if err := s.Rollup(ctx, now); err != nil {
			t.Fatalf("Rollup #%d: %v", i, err)
		}
	}
	p5, err := s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, base, base.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(p5) != 13 { // 10:00 .. 11:00 buckets
		t.Fatalf("5m buckets = %d, want 13", len(p5))
	}
	first := p5[0]
	if !first.At.Equal(base) || first.Count != 5 || !approx(first.Value, 2) || first.Min != 0 || first.Max != 4 {
		t.Errorf("first 5m bucket = %+v", first)
	}
	last := p5[12]
	if !last.At.Equal(base.Add(time.Hour)) || !approx(last.Value, 62) {
		t.Errorf("last 5m bucket = %+v", last)
	}
	p1, err := s.MetricSeries(ctx, "h", "cpu", domain.Gran1h, base, base.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(p1) != 1 || p1[0].Count != 60 || !approx(p1[0].Value, 29.5) || p1[0].Min != 0 || p1[0].Max != 59 {
		t.Fatalf("1h buckets = %+v", p1)
	}

	// Advance: the rest closes. Idempotent second run.
	now = base.Add(3 * time.Hour)
	for i := 0; i < 2; i++ {
		if err := s.Rollup(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	p5, _ = s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, base, now)
	p1, _ = s.MetricSeries(ctx, "h", "cpu", domain.Gran1h, base, now)
	if len(p5) != 24 || len(p1) != 2 || !approx(p1[1].Value, 89.5) || p1[1].Count != 60 {
		t.Fatalf("after full rollup: 5m=%d 1h=%+v", len(p5), p1)
	}
	var rows int
	if err := s.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM metrics_5m`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 48 { // 24 buckets x 2 series, no duplicates
		t.Errorf("metrics_5m rows = %d, want 48", rows)
	}
	disk, _ := s.MetricSeries(ctx, "h", "disk", domain.Gran1h, base, now)
	if len(disk) != 2 || disk[0].Value != 100 {
		t.Errorf("disk 1h = %+v", disk)
	}
	raw, _ := s.MetricSeries(ctx, "h", "cpu", domain.GranRaw, base, base.Add(4*time.Minute))
	if len(raw) != 5 || raw[4].Value != 4 || raw[4].Count != 1 {
		t.Errorf("raw = %+v", raw)
	}
	if _, err := s.MetricSeries(ctx, "h", "cpu", "bogus", base, now); err == nil {
		t.Error("unknown granularity should fail")
	}
}

func TestRollupEmptyDB(t *testing.T) {
	s := openTest(t)
	if err := s.Rollup(context.Background(), t0); err != nil {
		t.Fatal(err)
	}
	// data arriving later (older than now) is still rolled up since no watermark was set
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{metric("h", "cpu", 3, t0, nil)}})
	if err := s.Rollup(context.Background(), t0.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	p5, _ := s.MetricSeries(context.Background(), "h", "cpu", domain.Gran5m, t0, t0.Add(time.Hour))
	if len(p5) != 1 || p5[0].Value != 3 {
		t.Fatalf("5m = %+v", p5)
	}
}

func TestRollupBucketAndWatermarkBoundaries(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	at := func(d time.Duration, v float64) domain.Metric { return metric("h", "cpu", v, t0.Add(d), nil) }
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{
		at(4*time.Minute+59*time.Second+999*time.Millisecond, 1), // last ms of 10:00 bucket
		at(5*time.Minute, 7), // first ms of 10:05 bucket
	}})

	// now exactly on a bucket boundary closes the bucket ending there
	if err := s.Rollup(ctx, t0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	p5, _ := s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, t0, t0.Add(time.Hour))
	if len(p5) != 1 || p5[0].Value != 1 || p5[0].Count != 1 {
		t.Fatalf("after now=10:05: %+v", p5)
	}
	if w := watermark(t, s, watermark5m); w != ms(t0.Add(5*time.Minute)) {
		t.Errorf("5m watermark = %v", fromMS(w))
	}
	// no 1h row yet: the hour is not complete
	if n := count(t, s, "metrics_1h"); n != 0 {
		t.Errorf("metrics_1h = %d before the hour closed", n)
	}

	// one ms before the next boundary: nothing new closes
	if err := s.Rollup(ctx, t0.Add(10*time.Minute-time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if p5, _ = s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, t0, t0.Add(time.Hour)); len(p5) != 1 {
		t.Fatalf("bucket closed early: %+v", p5)
	}

	// Late sample for the already rolled-up 10:00 bucket: re-rolled by the
	// next Rollup (within the re-roll window before the watermark).
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{at(time.Minute, 100)}})
	// Late-but-open sample for 10:05: included when that bucket closes.
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{at(6*time.Minute, 9)}})
	if err := s.Rollup(ctx, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	p5, _ = s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, t0, t0.Add(time.Hour))
	if len(p5) != 2 || !approx(p5[0].Value, 50.5) || p5[0].Count != 2 || !approx(p5[1].Value, 8) || p5[1].Count != 2 {
		t.Fatalf("5m after late samples = %+v", p5)
	}
	if raw, _ := s.MetricSeries(ctx, "h", "cpu", domain.GranRaw, t0.Add(time.Minute), t0.Add(time.Minute)); len(raw) != 1 {
		t.Errorf("late raw sample must still be stored: %+v", raw)
	}

	// 1h closes once the 5m watermark reaches 11:00
	p1, _ := s.MetricSeries(ctx, "h", "cpu", domain.Gran1h, t0, t0)
	if len(p1) != 1 || p1[0].Count != 4 || !approx(p1[0].Value, 117.0/4) {
		t.Fatalf("1h = %+v", p1)
	}
	if w := watermark(t, s, watermark1h); w != ms(t0.Add(time.Hour)) {
		t.Errorf("1h watermark = %v", fromMS(w))
	}

	// Rollup with now before the watermark means the clock moved backwards
	// (the watermark came from a tick whose clock was ahead): the watermark is
	// clamped back to now, so later ticks are not stalled until real time
	// catches up (see TestRollupRecoversFromForwardClockJump). Rolled-up
	// buckets are kept as they are.
	if err := s.Rollup(ctx, t0); err != nil {
		t.Fatal(err)
	}
	if w := watermark(t, s, watermark5m); w != ms(t0) {
		t.Errorf("5m watermark = %v, want clamped to %v", fromMS(w), t0)
	}
	p5, _ = s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, t0, t0.Add(time.Hour))
	if len(p5) != 2 || !approx(p5[0].Value, 50.5) || !approx(p5[1].Value, 8) {
		t.Fatalf("5m after backwards tick = %+v", p5)
	}
	// The next normal tick re-aggregates and moves the watermark forward again.
	if err := s.Rollup(ctx, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if w := watermark(t, s, watermark5m); w != ms(t0.Add(time.Hour)) {
		t.Errorf("5m watermark = %v after the clock recovered", fromMS(w))
	}
	if p1, _ := s.MetricSeries(ctx, "h", "cpu", domain.Gran1h, t0, t0); len(p1) != 1 || p1[0].Count != 4 {
		t.Fatalf("1h after the clock recovered = %+v", p1)
	}
}

func TestRollupFirstSampleUnaligned(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	first := t0.Add(37*time.Minute + 13*time.Second)
	save(t, s, domain.CollectResult{Target: "h", At: first, Metrics: []domain.Metric{metric("h", "cpu", 2, first, nil)}})
	if err := s.Rollup(ctx, first.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	p5, _ := s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, t0, t0.Add(3*time.Hour))
	if len(p5) != 1 || !p5[0].At.Equal(t0.Add(35*time.Minute)) {
		t.Errorf("5m = %+v, want bucket at 10:35", p5)
	}
	p1, _ := s.MetricSeries(ctx, "h", "cpu", domain.Gran1h, t0, t0.Add(3*time.Hour))
	if len(p1) != 1 || !p1[0].At.Equal(t0) {
		t.Errorf("1h = %+v, want bucket at 10:00", p1)
	}
}

// ---------------------------------------------------------------------------
// Retention
// ---------------------------------------------------------------------------

// Defect B3: a sample saved after the rollup tick that closed its bucket is
// still rolled up (5m and 1h), by the next Rollup.
func TestRollupLateSample(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	b := time.Date(2026, 12, 16, 12, 55, 0, 0, time.UTC)
	save(t, s, domain.CollectResult{Target: "h", At: b.Add(3 * time.Minute), Metrics: []domain.Metric{metric("h", "m", 1, b.Add(3*time.Minute), nil)}})
	if err := s.Rollup(ctx, b.Add(5*time.Minute+2*time.Second)); err != nil { // tick 2s after the 13:00 boundary
		t.Fatal(err)
	}
	if c := scalarInt(t, s, `SELECT count FROM metrics_1h WHERE bucket = ?`, ms(b.Truncate(time.Hour))); c != 1 {
		t.Fatalf("1h bucket count before late sample = %d", c)
	}
	// a heavy collect started at 12:59:58 and was saved after the tick
	save(t, s, domain.CollectResult{Target: "h", At: b.Add(4*time.Minute + 58*time.Second), Metrics: []domain.Metric{metric("h", "m", 3, b.Add(4*time.Minute+58*time.Second), nil)}})
	if err := s.Rollup(ctx, b.Add(10*time.Minute+2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var avg float64
	var c int64
	if err := s.r.QueryRowContext(ctx, `SELECT avg, count FROM metrics_5m WHERE bucket = ?`, ms(b)).Scan(&avg, &c); err != nil {
		t.Fatal(err)
	}
	if c != 2 || !approx(avg, 2) {
		t.Errorf("5m bucket 12:55 avg=%v count=%d, want 2 / 2", avg, c)
	}
	if err := s.r.QueryRowContext(ctx, `SELECT avg, count FROM metrics_1h WHERE bucket = ?`, ms(b.Truncate(time.Hour))).Scan(&avg, &c); err != nil {
		t.Fatal(err)
	}
	if c != 2 || !approx(avg, 2) {
		t.Errorf("1h bucket 12:00 avg=%v count=%d, want 2 / 2", avg, c)
	}
	// repeated runs are idempotent
	for i := 0; i < 3; i++ {
		if err := s.Rollup(ctx, b.Add(10*time.Minute+2*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if n := scalarInt(t, s, `SELECT SUM(count) FROM metrics_5m`); n != 2 {
		t.Errorf("total 5m count after repeats = %d, want 2", n)
	}
	if w := scalarInt(t, s, `SELECT watermark FROM rollup_state WHERE name = '5m'`); w != ms(b.Add(10*time.Minute)) {
		t.Errorf("5m watermark = %v", fromMS(w))
	}
}
