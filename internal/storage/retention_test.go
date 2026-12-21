package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestApplyRetention(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	r := domain.DefaultRetention()
	now := t0.Add(100 * 24 * time.Hour)

	// raw samples: one just outside, one just inside the raw window
	outRaw := now.Add(-r.Raw - time.Minute)
	inRaw := now.Add(-r.Raw + time.Minute)
	save(t, s, domain.CollectResult{Target: "h", At: now, Metrics: []domain.Metric{
		metric("h", "cpu", 1, outRaw, nil), metric("h", "cpu", 2, inRaw, nil),
	}, Changes: []domain.ChangeEvent{
		{Target: "h", Kind: domain.ChangeDeploy, At: now.Add(-r.Changes - time.Second)},
		{Target: "h", Kind: domain.ChangeDeploy, At: now.Add(-r.Changes + time.Second)},
	}, Logs: []domain.LogEvent{
		{At: outRaw, Message: "old"}, {At: inRaw, Message: "new"},
	}})

	// Before any rollup, raw must be kept (guard by watermark).
	if err := s.ApplyRetention(ctx, now, r); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "metrics_raw"); n != 2 {
		t.Fatalf("raw before rollup = %d, want 2", n)
	}
	if err := s.Rollup(ctx, now); err != nil {
		t.Fatal(err)
	}

	// rollup rows directly at retention boundaries
	sid := int64(0)
	if err := s.r.QueryRowContext(ctx, `SELECT id FROM series WHERE name = 'cpu'`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	ins := func(table string, at time.Time) {
		if _, err := s.w.ExecContext(ctx, `INSERT OR REPLACE INTO `+table+` (series_id, bucket, avg, min, max, count) VALUES (?, ?, 1, 1, 1, 1)`, sid, ms(at)); err != nil {
			t.Fatal(err)
		}
	}
	ins("metrics_5m", now.Add(-r.Rollup5m-time.Hour))
	ins("metrics_5m", now.Add(-r.Rollup5m+time.Hour))
	ins("metrics_1h", now.Add(-r.Rollup1h-time.Hour))
	ins("metrics_1h", now.Add(-r.Rollup1h+time.Hour))
	n5Before, n1Before := count(t, s, "metrics_5m"), count(t, s, "metrics_1h")

	// incidents & contexts
	oldID, _ := s.CreateIncident(ctx, domain.Incident{RootCause: "h", StartedAt: now.Add(-95 * 24 * time.Hour)})
	newID, _ := s.CreateIncident(ctx, domain.Incident{RootCause: "h", StartedAt: now.Add(-24 * time.Hour)})
	if err := s.SaveContext(ctx, domain.IncidentContext{Incident: domain.Incident{ID: oldID}, CreatedAt: now.Add(-r.EvidenceBlobs - time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveContext(ctx, domain.IncidentContext{Incident: domain.Incident{ID: newID}, CreatedAt: now.Add(-r.EvidenceBlobs + time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: oldID, Note: "fixed", At: now.Add(-95 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}

	if err := s.ApplyRetention(ctx, now, r); err != nil {
		t.Fatal(err)
	}
	raw, _ := s.MetricSeries(ctx, "h", "cpu", domain.GranRaw, now.Add(-100*24*time.Hour), now)
	if len(raw) != 1 || raw[0].Value != 2 {
		t.Errorf("raw after retention = %+v", raw)
	}
	if got := count(t, s, "metrics_5m"); got != n5Before-1 {
		t.Errorf("metrics_5m = %d, want %d", got, n5Before-1)
	}
	if got := count(t, s, "metrics_1h"); got != n1Before-1 {
		t.Errorf("metrics_1h = %d, want %d", got, n1Before-1)
	}
	if ch, _ := s.ChangesBetween(ctx, nil, now.Add(-365*24*time.Hour), now); len(ch) != 1 {
		t.Errorf("changes after retention = %+v", ch)
	}
	if lg, _ := s.RecentLogs(ctx, "", time.Time{}, 10); len(lg) != 1 || lg[0].Message != "new" {
		t.Errorf("logs after retention = %+v", lg)
	}
	if _, err := s.LoadContext(ctx, oldID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("old context err = %v, want ErrNotFound", err)
	}
	if _, err := s.LoadContext(ctx, newID); err != nil {
		t.Errorf("new context err = %v", err)
	}
	if _, err := s.GetIncident(ctx, oldID); err != nil {
		t.Errorf("old incident must be kept: %v", err)
	}
	if rs, _ := s.Resolutions(ctx, oldID); len(rs) != 1 {
		t.Errorf("old resolution must be kept: %+v", rs)
	}
}

func TestRetentionWhenRollupIsBehind(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	r := domain.Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 0, Changes: 0, EvidenceBlobs: 0}

	// 10:00..12:55 every 5 min
	var m []domain.Metric
	for i := 0; i < 36; i++ {
		m = append(m, metric("h", "cpu", float64(i), t0.Add(time.Duration(i)*5*time.Minute), nil))
	}
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: m, Changes: []domain.ChangeEvent{
		{Kind: domain.ChangeDeploy, At: t0.Add(-365 * 24 * time.Hour)},
	}})
	// rollup only up to 10:30 (5m watermark 10:30, no complete hour)
	if err := s.Rollup(ctx, t0.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	now := t0.Add(10 * time.Hour) // everything is far past retention
	if err := s.ApplyRetention(ctx, now, r); err != nil {
		t.Fatal(err)
	}
	raw, _ := s.MetricSeries(ctx, "h", "cpu", domain.GranRaw, t0, now)
	// raw from 10:15 is kept: 10:30 onwards is not rolled up yet and
	// 10:15..10:30 is the late-data re-roll window before the watermark.
	if len(raw) != 33 || !raw[0].At.Equal(t0.Add(15*time.Minute)) {
		t.Fatalf("raw kept = %d from %v, want 33 from 10:15 (re-roll window + not yet rolled up)", len(raw), raw[0].At)
	}
	if n := count(t, s, "metrics_5m"); n != 6 {
		t.Errorf("metrics_5m = %d, want 6 (not yet rolled up to 1h)", n)
	}
	// zero durations keep forever
	if n := count(t, s, "changes"); n != 1 {
		t.Errorf("changes with Changes=0 = %d, want kept", n)
	}

	// catch up: rollup everything, then retention trims to the policy
	if err := s.Rollup(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyRetention(ctx, now, r); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "metrics_raw"); n != 0 {
		t.Errorf("metrics_raw after catch-up = %d, want 0", n)
	}
	if n := count(t, s, "metrics_5m"); n != 0 {
		t.Errorf("metrics_5m after catch-up = %d, want 0", n)
	}
	if n := count(t, s, "metrics_1h"); n != 3 {
		t.Errorf("metrics_1h = %d, want 3 (Rollup1h=0 keeps forever)", n)
	}
}

// Retention never deletes raw rows inside the re-roll window, even with a
// raw retention shorter than it, so a re-roll never shrinks a bucket.
func TestRetentionKeepsRerollWindow(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	b := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var mtr []domain.Metric
	for ts := b; ts.Before(b.Add(30 * time.Minute)); ts = ts.Add(time.Minute) {
		mtr = append(mtr, metric("h", "m", 1, ts, nil))
	}
	save(t, s, domain.CollectResult{Target: "h", At: b, Metrics: mtr})
	now := b.Add(30 * time.Minute)
	if err := s.Rollup(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyRetention(ctx, now, domain.Retention{Raw: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if oldest := fromMS(scalarInt(t, s, `SELECT MIN(ts) FROM metrics_raw`)); oldest.Before(now.Add(-15 * time.Minute)) {
		t.Errorf("raw before the re-roll window kept: oldest %s", oldest)
	} else if !oldest.Equal(now.Add(-15 * time.Minute)) {
		t.Errorf("raw inside the re-roll window deleted: oldest %s", oldest)
	}
	if err := s.Rollup(ctx, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := scalarInt(t, s, `SELECT SUM(count) FROM metrics_5m`); n != 30 {
		t.Errorf("5m total count after retention + re-roll = %d, want 30", n)
	}
}

func TestRetentionCapsLogRows(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	at := ms(t0)
	exec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO logs (target, at, message) SELECT 'app', ?, CAST(i AS TEXT) FROM n`, maxLogRows+25, at)
	if err := s.ApplyRetention(ctx, t0, domain.Retention{}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "logs"); n != maxLogRows {
		t.Fatalf("logs = %d, want %d", n, maxLogRows)
	}
	var oldest string
	if err := s.r.QueryRowContext(ctx, `SELECT message FROM logs ORDER BY id LIMIT 1`).Scan(&oldest); err != nil {
		t.Fatal(err)
	}
	if oldest != "26" {
		t.Errorf("oldest kept = %q, want 26", oldest)
	}
}

// ---------------------------------------------------------------------------
// incidents: children replacement, similar ordering details
// ---------------------------------------------------------------------------
