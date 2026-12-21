package storage

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestBaseline(t *testing.T) {
	ctx := context.Background()
	at := t0.Add(8 * 24 * time.Hour)

	t.Run("no data", func(t *testing.T) {
		s := openTest(t)
		if _, err := s.Baseline(ctx, "h", "cpu", nil, at); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("without last week", func(t *testing.T) {
		s := openTest(t)
		var ms []domain.Metric
		for i := 0; i < 4*60; i++ { // last 4 hours, 1/min, value 10
			ms = append(ms, metric("h", "cpu", 10, at.Add(-4*time.Hour+time.Duration(i)*time.Minute), nil))
		}
		ms = append(ms, metric("h", "cpu", 90, at, nil))
		save(t, s, domain.CollectResult{Target: "h", At: at, Metrics: ms})
		if err := s.Rollup(ctx, at.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		b, err := s.Baseline(ctx, "h", "cpu", nil, at)
		if err != nil {
			t.Fatal(err)
		}
		if b.Current != 90 || b.LastWeek != nil || b.Rolling24h == nil || !approx(*b.Rolling24h, 10) || b.Unit != "%" {
			t.Fatalf("baseline = %+v (rolling %v)", b, b.Rolling24h)
		}
	})

	t.Run("with last week", func(t *testing.T) {
		s := openTest(t)
		lw := at.Add(-7 * 24 * time.Hour)
		var ms []domain.Metric
		// last week: inside ±15m value 20, outside value 1000 (must be ignored)
		for i := -30; i <= 30; i++ {
			v := 20.0
			if i < -15 || i >= 20 { // buckets starting beyond +15m or before -15m
				v = 1000
			}
			ms = append(ms, metric("h", "cpu", v, lw.Add(time.Duration(i)*time.Minute), nil))
		}
		ms = append(ms, metric("h", "cpu", 50, at, nil))
		save(t, s, domain.CollectResult{Target: "h", At: at, Metrics: ms})
		if err := s.Rollup(ctx, at.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		b, err := s.Baseline(ctx, "h", "cpu", nil, at)
		if err != nil {
			t.Fatal(err)
		}
		if b.Current != 50 || b.LastWeek == nil || !approx(*b.LastWeek, 20) || b.Rolling24h != nil {
			t.Fatalf("baseline = %+v lastweek=%v rolling=%v", b, b.LastWeek, b.Rolling24h)
		}
	})

	t.Run("label sets not mixed", func(t *testing.T) {
		s := openTest(t)
		save(t, s, domain.CollectResult{Target: "h", At: at, Metrics: []domain.Metric{
			metric("h", "disk", 10, at.Add(-time.Minute), map[string]string{"path": "/"}),
			metric("h", "disk", 95, at, map[string]string{"path": "/data"}),
		}})
		b, err := s.Baseline(ctx, "h", "disk", map[string]string{"path": "/"}, at)
		if err != nil || b.Current != 10 || b.Labels["path"] != "/" {
			t.Fatalf("baseline / = %+v, %v", b, err)
		}
		b, err = s.Baseline(ctx, "h", "disk", map[string]string{"path": "/data"}, at)
		if err != nil || b.Current != 95 || b.Labels["path"] != "/data" {
			t.Fatalf("baseline /data = %+v, %v", b, err)
		}
		if _, err := s.Baseline(ctx, "h", "disk", nil, at); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unlabelled series of a labelled metric: err = %v, want ErrNotFound", err)
		}
	})
}

// Defect B1: Baseline must use the exact series named by labels.
// disk path=/ at 10% and path=/data at 95% are never mixed, in any field.
func TestBaselineExactSeriesByLabels(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	root := map[string]string{"path": "/"}
	data := map[string]string{"path": "/data"}
	start := fixNow.Add(-8 * 24 * time.Hour)
	var ms []domain.Metric
	for ts := start; !ts.After(fixNow); ts = ts.Add(time.Minute) {
		ms = append(ms,
			metric("h", "disk.used_percent", 10, ts, root),
			metric("h", "disk.used_percent", 95, ts, data))
	}
	// the / series has a newer sample, which the old code picked for any query
	ms = append(ms, metric("h", "disk.used_percent", 10, fixNow, root))
	save(t, s, domain.CollectResult{Target: "h", At: fixNow, Metrics: ms})
	if err := s.Rollup(ctx, fixNow); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		labels map[string]string
		want   float64
	}{{data, 95}, {root, 10}} {
		b, err := s.Baseline(ctx, "h", "disk.used_percent", tc.labels, fixNow)
		if err != nil {
			t.Fatalf("%v: %v", tc.labels, err)
		}
		if b.Current != tc.want || b.LastWeek == nil || !approx(*b.LastWeek, tc.want) ||
			b.Rolling24h == nil || !approx(*b.Rolling24h, tc.want) {
			t.Errorf("%v: baseline = %+v lastWeek=%v rolling=%v, want all %v", tc.labels, b, b.LastWeek, b.Rolling24h, tc.want)
		}
		if b.Labels["path"] != tc.labels["path"] || len(b.Labels) != 1 || b.Unit != "%" {
			t.Errorf("%v: labels/unit = %v %q", tc.labels, b.Labels, b.Unit)
		}
	}
	// the caller's map is copied, not aliased
	b, _ := s.Baseline(ctx, "h", "disk.used_percent", data, fixNow)
	b.Labels["path"] = "x"
	if data["path"] != "/data" {
		t.Error("Baseline aliases the caller's labels map")
	}
	// a series with no data / an unknown label set → wrapped ErrNotFound
	for _, l := range []map[string]string{nil, {"path": "/nope"}} {
		if _, err := s.Baseline(ctx, "h", "disk.used_percent", l, fixNow); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("labels %v: err = %v, want ErrNotFound", l, err)
		}
	}
	// the series exists but has no data at or before at → ErrNotFound
	if _, err := s.Baseline(ctx, "h", "disk.used_percent", data, start.Add(-time.Hour)); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("before first sample: err = %v, want ErrNotFound", err)
	}
}

// Defect B5: the 8-day synthetic series from verification report B. The value
// encodes day*1000 + minute of day, so the average tells which window was
// matched. LastWeek must be the mean over exactly [now-7d-15m, now-7d+15m).
func TestBaselineLastWeekWindowExact(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	start := fixNow.Add(-8*24*time.Hour - time.Hour).Truncate(time.Minute)
	val := func(ts time.Time) float64 {
		day := float64(ts.Sub(start.Truncate(24*time.Hour)) / (24 * time.Hour))
		return day*1000 + float64(ts.Hour()*60+ts.Minute())
	}
	type pt struct {
		at time.Time
		v  float64
	}
	var (
		mtr []domain.Metric
		all []pt
	)
	for ts := start; !ts.After(fixNow); ts = ts.Add(time.Minute) {
		mtr = append(mtr, domain.Metric{Target: "h", Name: "cpu", Value: val(ts), At: ts, Unit: "%"})
		all = append(all, pt{ts, val(ts)})
	}
	save(t, s, domain.CollectResult{Target: "h", At: fixNow, Metrics: mtr})
	if err := s.Rollup(ctx, fixNow); err != nil {
		t.Fatal(err)
	}
	mean := func(from, to time.Time) float64 { // [from, to)
		var sum, n float64
		for _, p := range all {
			if !p.at.Before(from) && p.at.Before(to) {
				sum += p.v
				n++
			}
		}
		return sum / n
	}
	for _, at := range []time.Time{fixNow, fixNow.Truncate(5 * time.Minute), fixNow.Add(-2 * time.Minute)} {
		b, err := s.Baseline(ctx, "h", "cpu", nil, at)
		if err != nil {
			t.Fatal(err)
		}
		lw := at.Add(-7 * 24 * time.Hour)
		exact := mean(lw.Add(-15*time.Minute), lw.Add(15*time.Minute))
		if b.LastWeek == nil {
			t.Fatalf("at %s: LastWeek nil", at)
		}
		// samples sit on whole minutes, so a bucket split mid-way is at most
		// half a minute off; the old window was off by ~2.
		if d := math.Abs(*b.LastWeek - exact); d > 0.75 {
			t.Errorf("at %s: LastWeek = %v, exact ±15m mean = %v (skew %v)", at.Format("15:04:05"), *b.LastWeek, exact, d)
		}
		if b.Rolling24h == nil {
			t.Fatalf("at %s: Rolling24h nil", at)
		}
	}

	// Aligned at: the window is exactly the six buckets [lw-15m, lw+15m).
	at := fixNow.Truncate(5 * time.Minute)
	lw := at.Add(-7 * 24 * time.Hour)
	b, _ := s.Baseline(ctx, "h", "cpu", nil, at)
	if want := mean(lw.Add(-15*time.Minute), lw.Add(15*time.Minute)); !approx(*b.LastWeek, want) {
		t.Errorf("aligned LastWeek = %v, want %v", *b.LastWeek, want)
	}
}

// Bucket boundaries: a bucket touching the window only at its end point does
// not count; a bucket half inside counts half.
func TestBaselineLastWeekBucketWeighting(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 16, 12, 2, 30, 0, time.UTC) // lw window 11:47:30 .. 12:17:30
	lw := at.Add(-7 * 24 * time.Hour)
	// one sample per 5m bucket from 11:35 to 12:25 (last week); value = 1 in
	// fully covered buckets, 100 in the two half-covered edge buckets, 1e6
	// in buckets outside the window.
	var mtr []domain.Metric
	for b := lw.Add(-30 * time.Minute).Truncate(5 * time.Minute); b.Before(lw.Add(25 * time.Minute)); b = b.Add(5 * time.Minute) {
		v := 1e6
		switch {
		case b.Equal(time.Date(2026, 12, 9, 11, 45, 0, 0, time.UTC)), b.Equal(time.Date(2026, 12, 9, 12, 15, 0, 0, time.UTC)):
			v = 100
		case b.After(time.Date(2026, 12, 9, 11, 45, 0, 0, time.UTC)) && b.Before(time.Date(2026, 12, 9, 12, 15, 0, 0, time.UTC)):
			v = 1
		}
		mtr = append(mtr, metric("h", "cpu", v, b.Add(time.Minute), nil))
	}
	mtr = append(mtr, metric("h", "cpu", 7, at, nil))
	save(t, s, domain.CollectResult{Target: "h", At: at, Metrics: mtr})
	if err := s.Rollup(ctx, at); err != nil {
		t.Fatal(err)
	}
	got, err := s.Baseline(ctx, "h", "cpu", nil, at)
	if err != nil || got.LastWeek == nil {
		t.Fatalf("baseline = %+v, %v", got, err)
	}
	// 5 full buckets (weight 5m, value 1) + 2 half buckets (weight 2.5m, value 100)
	want := (5*5*1.0 + 2*2.5*100) / (5*5 + 2*2.5)
	if !approx(*got.LastWeek, want) {
		t.Errorf("LastWeek = %v, want %v", *got.LastWeek, want)
	}
}
