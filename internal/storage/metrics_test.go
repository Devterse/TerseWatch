package storage

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestSaveResultAndLatestMetrics(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	up := true
	save(t, s, domain.CollectResult{Target: "host", At: t0, Up: &up, Metrics: []domain.Metric{
		metric("host", "disk.used_percent", 50, t0, map[string]string{"path": "/"}),
		metric("host", "disk.used_percent", 70, t0, map[string]string{"path": "/data"}),
		metric("host", "cpu.percent", 10, time.Time{}, nil), // zero At => r.At
		metric("host", "bad", math.NaN(), t0, nil),          // skipped
	}})
	save(t, s, domain.CollectResult{Target: "host", At: t0.Add(15 * time.Second), Metrics: []domain.Metric{
		metric("host", "disk.used_percent", 51, t0.Add(15*time.Second), map[string]string{"path": "/"}),
		metric("other", "cpu.percent", 99, t0.Add(15*time.Second), nil), // attributed to another target
	}})

	got, err := s.LatestMetrics(ctx, "host")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d metrics, want 4: %+v", len(got), got)
	}
	byKey := map[string]domain.Metric{}
	for _, m := range got {
		byKey[m.Name+fmt.Sprint(m.Labels)] = m
	}
	if m := byKey["disk.used_percent"+fmt.Sprint(map[string]string{"path": "/"})]; m.Value != 51 || !m.At.Equal(t0.Add(15*time.Second)) || m.Unit != "%" {
		t.Errorf("disk / = %+v", m)
	}
	if m := byKey["disk.used_percent"+fmt.Sprint(map[string]string{"path": "/data"})]; m.Value != 70 {
		t.Errorf("disk /data = %+v", m)
	}
	if m := byKey[domain.MetricUp+fmt.Sprint(map[string]string(nil))]; m.Value != 1 {
		t.Errorf("up = %+v", m)
	}
	if m := byKey["cpu.percent"+fmt.Sprint(map[string]string(nil))]; m.Value != 10 || !m.At.Equal(t0) {
		t.Errorf("cpu = %+v", m)
	}
	other, err := s.LatestMetrics(ctx, "other")
	if err != nil || len(other) != 1 || other[0].Value != 99 {
		t.Errorf("other = %+v, %v", other, err)
	}
	none, err := s.LatestMetrics(ctx, "missing")
	if err != nil || len(none) != 0 {
		t.Errorf("missing = %+v, %v", none, err)
	}
}

func TestCanonicalLabels(t *testing.T) {
	a, _ := canonicalLabels(map[string]string{"b": "2", "a": "1"})
	b, _ := canonicalLabels(map[string]string{"a": "1", "b": "2"})
	if a != b || a != `{"a":"1","b":"2"}` {
		t.Fatalf("labels not canonical: %s vs %s", a, b)
	}
	e, _ := canonicalLabels(nil)
	if e != "{}" {
		t.Fatalf("empty labels = %q", e)
	}
}

func TestSaveResultUpOnlyAndChangesOnly(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	// nothing to store is a no-op, not an error
	save(t, s, domain.CollectResult{Target: "h", At: t0})
	if n := count(t, s, "series"); n != 0 {
		t.Fatalf("empty result created %d series", n)
	}

	save(t, s, domain.CollectResult{Target: "web", At: t0, Up: boolPtr(true)})
	save(t, s, domain.CollectResult{Target: "web", At: t0.Add(10 * time.Second), Up: boolPtr(false)})
	pts, err := s.MetricSeries(ctx, "web", domain.MetricUp, domain.GranRaw, t0, t0.Add(time.Minute))
	if err != nil || len(pts) != 2 || pts[0].Value != 1 || pts[1].Value != 0 {
		t.Fatalf("up series = %+v, %v", pts, err)
	}
	if n := count(t, s, "changes") + count(t, s, "logs"); n != 0 {
		t.Errorf("up-only result wrote %d changes/logs", n)
	}

	// Up does not mutate the caller's Metrics slice
	m := make([]domain.Metric, 1, 4)
	m[0] = metric("web", "rt", 5, t0, nil)
	save(t, s, domain.CollectResult{Target: "web", At: t0.Add(20 * time.Second), Up: boolPtr(true), Metrics: m})
	if full := m[:2]; full[1].Name != "" {
		t.Errorf("caller slice backing array mutated: %+v", full[1])
	}

	save(t, s, domain.CollectResult{Target: "db", At: t0, Changes: []domain.ChangeEvent{
		{Kind: domain.ChangeProcessRestart, Detail: map[string]string{"uptime": "3"}},
	}})
	if n := count(t, s, "metrics_raw"); n != 4 { // 3 up + 1 rt
		t.Errorf("metrics_raw = %d, want 4", n)
	}
	ch, err := s.ChangesBetween(ctx, []string{"db"}, t0, t0)
	if err != nil || len(ch) != 1 || ch[0].Target != "db" || ch[0].Detail["uptime"] != "3" {
		t.Errorf("changes = %+v, %v", ch, err)
	}
}

func TestSaveResultSkipsInvalidMetricsAndUpdatesUnit(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{
		{Name: "a", Value: math.NaN()},
		{Name: "b", Value: math.Inf(1)},
		{Name: "", Value: 1},
		{Name: "c", Value: 2}, // target and At default from the result
	}})
	got, err := s.LatestMetrics(ctx, "h")
	if err != nil || len(got) != 1 || got[0].Name != "c" || !got[0].At.Equal(t0) || got[0].Unit != "" {
		t.Fatalf("latest = %+v, %v", got, err)
	}
	// On the upsert path (series not cached, e.g. after a restart) a later
	// unit fills in an empty one, and an empty unit never clears it.
	// (The cached path is covered by TestUnitAppearsWhileCached.)
	resetCache := func() {
		s.mu.Lock()
		s.series = map[seriesKey]seriesEntry{}
		s.mu.Unlock()
	}
	resetCache()
	save(t, s, domain.CollectResult{Target: "h", At: t0.Add(time.Second), Metrics: []domain.Metric{{Name: "c", Value: 3, Unit: "ms"}}})
	resetCache()
	save(t, s, domain.CollectResult{Target: "h", At: t0.Add(2 * time.Second), Metrics: []domain.Metric{{Name: "c", Value: 4}}})
	got, _ = s.LatestMetrics(ctx, "h")
	if len(got) != 1 || got[0].Unit != "ms" || got[0].Value != 4 {
		t.Errorf("unit after updates = %+v", got)
	}
}

func TestUnitAppearsWhileCached(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	m := func(v float64, at time.Time, unit string) domain.CollectResult {
		return domain.CollectResult{Target: "h", At: at, Metrics: []domain.Metric{{Name: "lat", Value: v, At: at, Unit: unit}}}
	}
	// series created without a unit and cached
	for i := 0; i < 3; i++ {
		save(t, s, m(1, t0.Add(time.Duration(i)*time.Minute), ""))
	}
	if got, _ := s.LatestMetrics(ctx, "h"); len(got) != 1 || got[0].Unit != "" {
		t.Fatalf("before = %+v", got)
	}
	// the unit appears later: recorded without reopening or clearing the cache
	save(t, s, m(2, t0.Add(10*time.Minute), "ms"))
	got, err := s.LatestMetrics(ctx, "h")
	if err != nil || len(got) != 1 || got[0].Unit != "ms" {
		t.Fatalf("LatestMetrics unit = %+v, %v; want ms", got, err)
	}
	b, err := s.Baseline(ctx, "h", "lat", nil, t0.Add(10*time.Minute))
	if err != nil || b.Unit != "ms" {
		t.Fatalf("Baseline unit = %q, %v; want ms", b.Unit, err)
	}
	s.mu.Lock()
	e := s.series[seriesKey{target: "h", name: "lat", labels: "{}"}]
	s.mu.Unlock()
	if e.unit != "ms" {
		t.Errorf("cached unit = %q, want ms", e.unit)
	}

	// Common case: same unit (or empty) on a cached series issues no write to
	// series. Verified with a trigger that would abort any series update.
	exec(t, s, `CREATE TRIGGER no_series_update BEFORE UPDATE ON series BEGIN SELECT RAISE(ABORT, 'unexpected series write'); END`)
	save(t, s, m(3, t0.Add(11*time.Minute), "ms"))
	save(t, s, m(4, t0.Add(12*time.Minute), ""))
	if got, _ := s.LatestMetrics(ctx, "h"); got[0].Unit != "ms" || got[0].Value != 4 {
		t.Errorf("empty unit must not clear: %+v", got)
	}
	// a different non-empty unit does update the row (trigger proves the write)
	err = s.SaveResult(ctx, m(5, t0.Add(13*time.Minute), "s"))
	if err == nil || !strings.Contains(err.Error(), "unexpected series write") {
		t.Fatalf("changed unit: err = %v, want a series write", err)
	}
	exec(t, s, `DROP TRIGGER no_series_update`)
	// the failed transaction must not have poisoned the cache
	s.mu.Lock()
	e = s.series[seriesKey{target: "h", name: "lat", labels: "{}"}]
	s.mu.Unlock()
	if e.unit != "ms" {
		t.Errorf("cache after rollback = %q, want ms", e.unit)
	}
	save(t, s, m(5, t0.Add(13*time.Minute), "s"))
	if got, _ := s.LatestMetrics(ctx, "h"); got[0].Unit != "s" {
		t.Errorf("unit after change = %+v", got)
	}

	// several samples of a new series with a late unit inside one result
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{
		{Name: "q", Value: 1}, {Name: "q", Value: 2, At: t0.Add(time.Second), Unit: "req"}, {Name: "q", Value: 3, At: t0.Add(2 * time.Second)},
	}})
	got, _ = s.LatestMetrics(ctx, "h")
	for _, g := range got {
		if g.Name == "q" && (g.Unit != "req" || g.Value != 3) {
			t.Errorf("q = %+v", g)
		}
	}
	if n := count(t, s, "series"); n != 2 {
		t.Errorf("series rows = %d, want 2", n)
	}
}

func TestMetricSeriesMergesLabelSetsAtEachGranularity(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	// Two disks: "/" sampled every minute with value 10, "/data" only at
	// minutes 0 and 1 with values 40 and 50.
	var m []domain.Metric
	for i := 0; i < 60; i++ {
		at := t0.Add(time.Duration(i) * time.Minute)
		m = append(m, metric("h", "disk", 10, at, map[string]string{"path": "/"}))
	}
	m = append(m,
		metric("h", "disk", 40, t0, map[string]string{"path": "/data"}),
		metric("h", "disk", 50, t0.Add(time.Minute), map[string]string{"path": "/data"}),
		metric("h", "other", 999, t0, nil), // different metric is never mixed in
	)
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: m})
	if err := s.Rollup(ctx, t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	raw, err := s.MetricSeries(ctx, "h", "disk", "", t0, t0) // "" means raw
	if err != nil || len(raw) != 1 {
		t.Fatalf("raw = %+v, %v", raw, err)
	}
	if p := raw[0]; !approx(p.Value, 25) || p.Min != 10 || p.Max != 40 || p.Count != 2 {
		t.Errorf("raw merged point = %+v", p)
	}

	p5, err := s.MetricSeries(ctx, "h", "disk", domain.Gran5m, t0, t0.Add(time.Hour))
	if err != nil || len(p5) != 12 {
		t.Fatalf("5m = %d points, %v", len(p5), err)
	}
	// first bucket: 5 x 10 ("/") + 40, 50 ("/data") -> (50+90)/7
	if p := p5[0]; !approx(p.Value, 140.0/7) || p.Min != 10 || p.Max != 50 || p.Count != 7 {
		t.Errorf("5m merged bucket = %+v", p)
	}
	if p := p5[1]; p.Value != 10 || p.Count != 5 {
		t.Errorf("5m single-label bucket = %+v", p)
	}

	p1, err := s.MetricSeries(ctx, "h", "disk", domain.Gran1h, t0, t0)
	if err != nil || len(p1) != 1 {
		t.Fatalf("1h = %+v, %v", p1, err)
	}
	if p := p1[0]; !approx(p.Value, (600.0+90)/62) || p.Min != 10 || p.Max != 50 || p.Count != 62 {
		t.Errorf("1h merged bucket = %+v", p)
	}

	// range bounds are inclusive on bucket start
	if pts, _ := s.MetricSeries(ctx, "h", "disk", domain.Gran5m, t0.Add(5*time.Minute), t0.Add(10*time.Minute)); len(pts) != 2 {
		t.Errorf("inclusive 5m range = %d points, want 2", len(pts))
	}
	if pts, _ := s.MetricSeries(ctx, "nope", "disk", domain.Gran1h, t0, t0.Add(time.Hour)); len(pts) != 0 {
		t.Errorf("unknown target = %+v", pts)
	}
}

// ---------------------------------------------------------------------------
// Rollup boundaries, watermarks, late samples
// ---------------------------------------------------------------------------

func TestSeriesLabels(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{
		metric("h", "disk", 1, t0, map[string]string{"path": "/var"}),
		metric("h", "disk", 2, t0, map[string]string{"path": "/", "dev": "sda"}),
		metric("h", "disk", 3, t0, nil),
		metric("h", "disk", 4, t0, map[string]string{"path": "/"}),
		metric("h", "disk", 5, t0.Add(time.Second), map[string]string{"path": "/"}), // same series again
		metric("h", "cpu", 1, t0, map[string]string{"core": "0"}),
		metric("other", "disk", 1, t0, map[string]string{"path": "/x"}),
	}})

	got, err := s.SeriesLabels(ctx, "h", "disk")
	if err != nil {
		t.Fatal(err)
	}
	// ordered by canonical JSON: {"dev":..} < {"path":"/"} < {"path":"/var"} < {}
	want := []map[string]string{
		{"dev": "sda", "path": "/"},
		{"path": "/"},
		{"path": "/var"},
		{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SeriesLabels = %#v, want %#v", got, want)
	}
	if got[3] == nil {
		t.Error("unlabelled series must be an empty non-nil map")
	}
	// stable across calls
	again, err := s.SeriesLabels(ctx, "h", "disk")
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Errorf("second call = %v, %v", again, err)
	}

	none, err := s.SeriesLabels(ctx, "h", "nope")
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("unknown metric = %#v, %v; want empty non-nil", none, err)
	}
}

func TestMetricSeriesForIsolatesSeries(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	root := map[string]string{"path": "/"}
	data := map[string]string{"path": "/data"}
	base := t0 // aligned to the hour
	var ms []domain.Metric
	for i := 0; i < 120; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		ms = append(ms,
			metric("h", "disk", 10, at, root),
			metric("h", "disk", 90, at, data),
			metric("h", "disk", 50, at, nil))
	}
	save(t, s, domain.CollectResult{Target: "h", At: base, Metrics: ms})
	if err := s.Rollup(ctx, base.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	end := base.Add(3 * time.Hour)

	cases := []struct {
		g    domain.Granularity
		n    int
		cnt  int
		name string
	}{
		{domain.GranRaw, 120, 1, "raw"},
		{"", 120, 1, "default"},
		{domain.Gran5m, 24, 5, "5m"},
		{domain.Gran1h, 2, 60, "1h"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, sc := range []struct {
				labels map[string]string
				v      float64
			}{{root, 10}, {data, 90}, {nil, 50}, {map[string]string{}, 50}} {
				pts, err := s.MetricSeriesFor(ctx, "h", "disk", sc.labels, c.g, base, end)
				if err != nil {
					t.Fatal(err)
				}
				if len(pts) != c.n {
					t.Fatalf("labels %v: %d points, want %d", sc.labels, len(pts), c.n)
				}
				for _, p := range pts {
					if p.Value != sc.v || p.Min != sc.v || p.Max != sc.v || p.Count != c.cnt {
						t.Fatalf("labels %v: point %+v mixes series (want value %v count %d)", sc.labels, p, sc.v, c.cnt)
					}
				}
			}
			// MetricSeries still merges all label sets
			merged, err := s.MetricSeries(ctx, "h", "disk", c.g, base, end)
			if err != nil || len(merged) != c.n || merged[0].Value != 50 || merged[0].Min != 10 || merged[0].Max != 90 || merged[0].Count != 3*c.cnt {
				t.Fatalf("merged = %+v, %v", merged[:min(1, len(merged))], err)
			}
		})
	}

	// range bounds are honoured
	pts, err := s.MetricSeriesFor(ctx, "h", "disk", root, domain.GranRaw, base.Add(10*time.Minute), base.Add(19*time.Minute))
	if err != nil || len(pts) != 10 || !pts[0].At.Equal(base.Add(10*time.Minute)) {
		t.Errorf("bounded = %d points, %v", len(pts), err)
	}
}

func TestMetricSeriesForUnknownSeries(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{
		metric("h", "disk", 1, t0, map[string]string{"path": "/"}),
	}})
	for _, c := range []struct {
		target, metric string
		labels         map[string]string
	}{
		{"h", "disk", map[string]string{"path": "/nope"}},
		{"h", "disk", nil}, // no unlabelled series exists
		{"h", "disk", map[string]string{"path": "/", "x": "y"}},
		{"h", "nope", map[string]string{"path": "/"}},
		{"nope", "disk", map[string]string{"path": "/"}},
	} {
		for _, g := range []domain.Granularity{domain.GranRaw, domain.Gran5m, domain.Gran1h} {
			pts, err := s.MetricSeriesFor(ctx, c.target, c.metric, c.labels, g, t0.Add(-time.Hour), t0.Add(time.Hour))
			if err != nil || pts == nil || len(pts) != 0 {
				t.Errorf("%s/%s %v %s = %#v, %v; want empty non-nil", c.target, c.metric, c.labels, g, pts, err)
			}
		}
	}
	if _, err := s.MetricSeriesFor(ctx, "h", "disk", nil, "bogus", t0, t0); err == nil {
		t.Error("unknown granularity: want error")
	}
}

// A raw sample is keyed by (series, timestamp): saving the same series and
// timestamp again replaces the stored value instead of adding a second row.
func TestSaveResultReplacesSameSeriesAndTimestamp(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{metric("h", "cpu", 1, t0, nil)}})
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{
		metric("h", "cpu", 2, t0, nil), metric("h", "cpu", 3, t0, nil),
	}})
	if n := count(t, s, "metrics_raw"); n != 1 {
		t.Fatalf("metrics_raw = %d rows, want 1", n)
	}
	pts, err := s.MetricSeries(ctx, "h", "cpu", domain.GranRaw, t0, t0)
	if err != nil || len(pts) != 1 || pts[0].Value != 3 || pts[0].Count != 1 {
		t.Errorf("points = %+v, %v; want one point 3", pts, err)
	}
}
