package storage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// unaligned "now" (not on a 5m boundary) used by the fix-round tests.
var fixNow = time.Date(2026, 12, 16, 14, 7, 30, 0, time.UTC)

func openTest(t *testing.T) *SQLite {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "sub", "tw.db"), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

func save(t *testing.T, s *SQLite, r domain.CollectResult) {
	t.Helper()
	if err := s.SaveResult(context.Background(), r); err != nil {
		t.Fatalf("SaveResult: %v", err)
	}
}

func metric(target, name string, v float64, at time.Time, labels map[string]string) domain.Metric {
	return domain.Metric{Target: target, Name: name, Value: v, At: at, Labels: labels, Unit: "%"}
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func count(t *testing.T, s *SQLite, table string) int {
	t.Helper()
	var n int
	if err := s.r.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func boolPtr(b bool) *bool { return &b }

// exec runs a raw statement on the writer (to set up corrupt or edge-case rows).
func exec(t *testing.T, s *SQLite, q string, args ...any) {
	t.Helper()
	if _, err := s.w.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func scalarInt(t *testing.T, s *SQLite, q string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := s.r.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	return n
}

func TestOpenErrors(t *testing.T) {
	if _, err := Open(context.Background(), "", nil); err == nil {
		t.Error("empty path: want error")
	}
	// parent "directory" is a regular file -> MkdirAll fails
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), filepath.Join(f, "tw.db"), nil); err == nil || !strings.Contains(err.Error(), "data dir") {
		t.Errorf("file as parent dir: err = %v", err)
	}
	// not a SQLite database
	junk := filepath.Join(t.TempDir(), "junk.db")
	if err := os.WriteFile(junk, []byte(strings.Repeat("not a database ", 200)), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(context.Background(), junk, nil); err == nil {
		s.Close()
		t.Error("junk file: want error")
	}
	// already cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s, err := Open(ctx, filepath.Join(t.TempDir(), "c.db"), nil); err == nil {
		s.Close()
		t.Error("cancelled ctx: want error")
	}
}

func TestHelpers(t *testing.T) {
	if got := placeholders(0); got != "" {
		t.Errorf("placeholders(0) = %q", got)
	}
	if got := placeholders(3); got != "?,?,?" {
		t.Errorf("placeholders(3) = %q", got)
	}
	if l, err := parseLabels(""); l != nil || err != nil {
		t.Errorf("parseLabels empty = %v, %v", l, err)
	}
	if _, err := parseLabels("{bad"); err == nil {
		t.Error("parseLabels bad json: want error")
	}
	// withTimeout keeps an existing deadline
	dl := time.Now().Add(time.Hour)
	ctx, cancel := context.WithDeadline(context.Background(), dl)
	defer cancel()
	c2, cancel2 := withTimeout(ctx, time.Second)
	defer cancel2()
	if got, _ := c2.Deadline(); !got.Equal(dl) {
		t.Errorf("deadline = %v, want %v", got, dl)
	}
	c3, cancel3 := withTimeout(context.Background(), time.Second)
	defer cancel3()
	if _, ok := c3.Deadline(); !ok {
		t.Error("withTimeout without deadline should add one")
	}
}

// ---------------------------------------------------------------------------
// error paths: closed DB, cancelled ctx, ErrNotFound wrapping
// ---------------------------------------------------------------------------

// allOps calls every Store method once and returns their errors by name.
func allOps(ctx context.Context, s *SQLite) map[string]error {
	inc := domain.Incident{ID: 1, RootCause: "db", StartedAt: t0}
	return map[string]error{
		"SaveResult": s.SaveResult(ctx, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{metric("h", "cpu", 1, t0, nil)}}),
		"SaveResult/changes": s.SaveResult(ctx, domain.CollectResult{Target: "h", At: t0,
			Changes: []domain.ChangeEvent{{Kind: domain.ChangeDeploy}}}),
		"LatestMetrics":    second(s.LatestMetrics(ctx, "h")),
		"MetricSeries":     second(s.MetricSeries(ctx, "h", "cpu", domain.GranRaw, t0, t0)),
		"RecentLogs":       second(s.RecentLogs(ctx, "h", t0, 1)),
		"ChangesBetween":   second(s.ChangesBetween(ctx, []string{"h"}, t0, t0)),
		"Baseline":         second(s.Baseline(ctx, "h", "cpu", nil, t0)),
		"CreateIncident":   second(s.CreateIncident(ctx, inc)),
		"UpdateIncident":   s.UpdateIncident(ctx, inc),
		"GetIncident":      second(s.GetIncident(ctx, 1)),
		"OpenIncidents":    second(s.OpenIncidents(ctx)),
		"SaveContext":      s.SaveContext(ctx, domain.IncidentContext{Incident: inc}),
		"LoadContext":      second(s.LoadContext(ctx, 1)),
		"SaveResolution":   s.SaveResolution(ctx, domain.Resolution{IncidentID: 1, Note: "n"}),
		"Resolutions":      second(s.Resolutions(ctx, 1)),
		"SimilarIncidents": second(s.SimilarIncidents(ctx, domain.IncidentSignature{RootCause: "db"}, 0, 0)),
		"SeriesLabels":     second(s.SeriesLabels(ctx, "h", "cpu")),
		"MetricSeriesFor":  second(s.MetricSeriesFor(ctx, "h", "cpu", nil, domain.GranRaw, t0, t0)),
		"LastNotified":     second(s.LastNotified(ctx, "k")),
		"SetLastNotified":  s.SetLastNotified(ctx, "k", t0),
		"Rollup":           s.Rollup(ctx, t0),
		"ApplyRetention":   s.ApplyRetention(ctx, t0, domain.DefaultRetention()),
	}
}

func second[T any](_ T, err error) error { return err }

func TestOpsOnClosedDB(t *testing.T) {
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "tw.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for name, err := range allOps(context.Background(), s) {
		if err == nil {
			t.Errorf("%s on closed DB: want error", name)
			continue
		}
		if !strings.HasPrefix(err.Error(), "storage: ") {
			t.Errorf("%s: error lacks context: %v", name, err)
		}
		if errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: closed DB must not look like ErrNotFound: %v", name, err)
		}
	}
}

func TestOpsWithCancelledContext(t *testing.T) {
	s := openTest(t)
	// seed so that read paths have rows to iterate
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{metric("h", "cpu", 1, t0, nil)}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, err := range allOps(ctx, s) {
		if err == nil {
			t.Errorf("%s with cancelled ctx: want error", name)
		} else if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "interrupted") && !strings.Contains(err.Error(), "cancel") {
			t.Errorf("%s: err = %v, want a cancellation", name, err)
		}
	}
	// the store remains usable afterwards
	if _, err := s.LatestMetrics(context.Background(), "h"); err != nil {
		t.Fatalf("store unusable after cancelled calls: %v", err)
	}
}

func TestNotFoundWrapping(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	cases := map[string]error{
		"GetIncident":    second(s.GetIncident(ctx, 42)),
		"UpdateIncident": s.UpdateIncident(ctx, domain.Incident{ID: 42, RootCause: "db"}),
		"LoadContext":    second(s.LoadContext(ctx, 42)),
		"SaveResolution": s.SaveResolution(ctx, domain.Resolution{IncidentID: 42, Note: "x"}),
		"Baseline":       second(s.Baseline(ctx, "h", "cpu", nil, t0)),
	}
	for name, err := range cases {
		if !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: err = %v, want wrapped ErrNotFound", name, err)
		} else if !strings.HasPrefix(err.Error(), "storage: ") {
			t.Errorf("%s: missing context: %v", name, err)
		}
	}
	if err := s.SaveContext(ctx, domain.IncidentContext{}); err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("SaveContext without id: err = %v", err)
	}
	// empty reads are not errors
	if r, err := s.Resolutions(ctx, 42); err != nil || len(r) != 0 {
		t.Errorf("Resolutions = %v, %v", r, err)
	}
	if r, err := s.OpenIncidents(ctx); err != nil || len(r) != 0 {
		t.Errorf("OpenIncidents = %v, %v", r, err)
	}
}

func TestCorruptRowsReportErrors(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{metric("h", "cpu", 1, t0, nil)}})
	exec(t, s, `UPDATE series SET labels = '{bad' WHERE name = 'cpu'`)
	if _, err := s.LatestMetrics(ctx, "h"); err == nil {
		t.Error("LatestMetrics with bad labels: want error")
	}

	exec(t, s, `INSERT INTO changes (target, kind, at, detail) VALUES ('h', 'deploy', ?, '{bad')`, ms(t0))
	if _, err := s.ChangesBetween(ctx, nil, t0, t0); err == nil {
		t.Error("ChangesBetween with bad detail: want error")
	}

	id, err := s.CreateIncident(ctx, domain.Incident{RootCause: "db", StartedAt: t0, Alerts: []domain.AlertEvent{{Rule: "r"}}})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, s, `UPDATE incident_alerts SET alert = '{bad' WHERE incident_id = ?`, id)
	if _, err := s.GetIncident(ctx, id); err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetIncident with bad alert: err = %v", err)
	}
	if _, err := s.OpenIncidents(ctx); err == nil {
		t.Error("OpenIncidents with bad alert: want error")
	}
	exec(t, s, `UPDATE incidents SET impacted = '{bad' WHERE id = ?`, id)
	if _, err := s.GetIncident(ctx, id); err == nil {
		t.Error("GetIncident with bad impacted: want error")
	}
	if _, err := s.OpenIncidents(ctx); err == nil {
		t.Error("OpenIncidents with bad impacted: want error")
	}

	exec(t, s, `INSERT INTO incident_context (incident_id, created_at, blob) VALUES (?, 0, '{bad')`, id)
	if _, err := s.LoadContext(ctx, id); err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("LoadContext with bad blob: err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// SaveResult
// ---------------------------------------------------------------------------

func TestConcurrentReadersAndWriters(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	id, err := s.CreateIncident(ctx, domain.Incident{RootCause: "h", StartedAt: t0})
	if err != nil {
		t.Fatal(err)
	}
	const n = 40
	var wg sync.WaitGroup
	errs := make(chan error, 16*n)
	stop := make(chan struct{})

	wg.Add(1)
	go func() { // writer
		defer wg.Done()
		defer close(stop)
		for i := 0; i < n; i++ {
			at := t0.Add(time.Duration(i) * time.Minute)
			if err := s.SaveResult(ctx, domain.CollectResult{Target: "h", At: at, Up: boolPtr(i%2 == 0),
				Metrics: []domain.Metric{metric("h", "cpu", float64(i), at, map[string]string{"core": fmt.Sprint(i % 2)})},
				Logs:    []domain.LogEvent{{Level: "ERROR", Message: fmt.Sprint(i)}},
				Changes: []domain.ChangeEvent{{Kind: domain.ChangeConfigChange}},
			}); err != nil {
				errs <- err
			}
			if i%5 == 0 {
				if err := s.Rollup(ctx, at); err != nil {
					errs <- err
				}
				if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: id, Note: fmt.Sprint(i)}); err != nil {
					errs <- err
				}
				if err := s.ApplyRetention(ctx, at, domain.DefaultRetention()); err != nil {
					errs <- err
				}
			}
		}
	}()
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() { // readers
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, e1 := s.MetricSeries(ctx, "h", "cpu", domain.GranRaw, t0, t0.Add(time.Hour))
				_, e2 := s.MetricSeries(ctx, "h", "cpu", domain.Gran5m, t0, t0.Add(time.Hour))
				_, e3 := s.RecentLogs(ctx, "h", t0, 10)
				_, e4 := s.ChangesBetween(ctx, nil, t0, t0.Add(time.Hour))
				_, e5 := s.Baseline(ctx, "h", "cpu", nil, t0.Add(time.Hour))
				_, e6 := s.OpenIncidents(ctx)
				_, e7 := s.Resolutions(ctx, id)
				_, e8 := s.LatestMetrics(ctx, "h")
				for _, e := range []error{e1, e2, e3, e4, e6, e7, e8} {
					if e != nil {
						errs <- e
					}
				}
				if e5 != nil && !errors.Is(e5, domain.ErrNotFound) {
					errs <- e5
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := count(t, s, "logs"); got != n {
		t.Errorf("logs = %d, want %d", got, n)
	}
}

// ---------------------------------------------------------------------------
// fault injection inside transactions (SQLite triggers that abort)
// ---------------------------------------------------------------------------

func TestConcurrentWriters(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	const workers, per = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, workers*per*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			target := fmt.Sprintf("t%d", w%3) // share series across goroutines
			for i := 0; i < per; i++ {
				at := t0.Add(time.Duration(i) * time.Second)
				if err := s.SaveResult(ctx, domain.CollectResult{Target: target, At: at, Metrics: []domain.Metric{
					metric(target, "cpu", float64(i), at, map[string]string{"w": fmt.Sprint(w % 2)}),
				}}); err != nil {
					errs <- err
				}
				if _, err := s.LatestMetrics(ctx, target); err != nil {
					errs <- err
				}
				if i%10 == 0 {
					if _, err := s.CreateIncident(ctx, domain.Incident{RootCause: target, StartedAt: at}); err != nil {
						errs <- err
					}
					if err := s.Rollup(ctx, at); err != nil {
						errs <- err
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	// 8 workers write 6 series (3 targets x 2 label sets); workers sharing a
	// series write the same timestamps, and a sample is keyed by (series, ts).
	if n := count(t, s, "metrics_raw"); n != 6*per {
		t.Errorf("metrics_raw = %d, want %d", n, 6*per)
	}
	if n := count(t, s, "series"); n != 6 {
		t.Errorf("series = %d, want 6", n)
	}
}

// failOn installs a trigger that aborts every `op` (INSERT/UPDATE/DELETE) on
// table and returns a func removing it.
func failOn(t *testing.T, s *SQLite, op, table string) func() {
	t.Helper()
	name := "fail_" + strings.ToLower(op) + "_" + table
	exec(t, s, `CREATE TRIGGER `+name+` BEFORE `+op+` ON `+table+` BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	return func() { exec(t, s, `DROP TRIGGER `+name) }
}

func TestTransactionsRollBackOnFailure(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	inc := domain.Incident{RootCause: "db", StartedAt: t0,
		Alerts:   []domain.AlertEvent{{Rule: "a"}},
		Messages: []domain.MessageRef{{Channel: "telegram", ChatID: 1, MessageID: 2}}}

	t.Run("create incident: alert insert fails", func(t *testing.T) {
		defer failOn(t, s, "INSERT", "incident_alerts")()
		if _, err := s.CreateIncident(ctx, inc); err == nil || !strings.Contains(err.Error(), "insert alert") {
			t.Fatalf("err = %v", err)
		}
		if n := count(t, s, "incidents"); n != 0 {
			t.Errorf("incidents = %d after failed create, want 0", n)
		}
	})
	t.Run("create incident: message insert fails", func(t *testing.T) {
		defer failOn(t, s, "INSERT", "incident_messages")()
		if _, err := s.CreateIncident(ctx, inc); err == nil || !strings.Contains(err.Error(), "insert message") {
			t.Fatalf("err = %v", err)
		}
		if n := count(t, s, "incidents") + count(t, s, "incident_alerts"); n != 0 {
			t.Errorf("rows left after failed create = %d", n)
		}
	})
	t.Run("create incident: incident insert fails", func(t *testing.T) {
		defer failOn(t, s, "INSERT", "incidents")()
		if _, err := s.CreateIncident(ctx, inc); err == nil {
			t.Fatal("want error")
		}
	})

	id, err := s.CreateIncident(ctx, inc)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("update incident: clearing children fails", func(t *testing.T) {
		defer failOn(t, s, "DELETE", "incident_alerts")()
		upd := inc
		upd.ID, upd.Summary = id, "changed"
		if err := s.UpdateIncident(ctx, upd); err == nil || !strings.Contains(err.Error(), "clear children") {
			t.Fatalf("err = %v", err)
		}
		if got, _ := s.GetIncident(ctx, id); got.Summary != "" || len(got.Alerts) != 1 {
			t.Errorf("partial update persisted: %+v", got)
		}
	})
	t.Run("update incident: children insert fails", func(t *testing.T) {
		defer failOn(t, s, "INSERT", "incident_alerts")()
		upd := inc
		upd.ID, upd.Summary = id, "changed"
		if err := s.UpdateIncident(ctx, upd); err == nil {
			t.Fatal("want error")
		}
		if got, _ := s.GetIncident(ctx, id); got.Summary != "" || len(got.Alerts) != 1 || len(got.Messages) != 1 {
			t.Errorf("partial update persisted: %+v", got)
		}
	})
	t.Run("update incident: row update fails", func(t *testing.T) {
		defer failOn(t, s, "UPDATE", "incidents")()
		upd := inc
		upd.ID = id
		if err := s.UpdateIncident(ctx, upd); err == nil || errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("save context and resolution fail", func(t *testing.T) {
		defer failOn(t, s, "INSERT", "incident_context")()
		defer failOn(t, s, "INSERT", "resolutions")()
		if err := s.SaveContext(ctx, domain.IncidentContext{Incident: domain.Incident{ID: id}}); err == nil {
			t.Error("SaveContext: want error")
		}
		if err := s.SaveResolution(ctx, domain.Resolution{IncidentID: id, Note: "x"}); err == nil || errors.Is(err, domain.ErrNotFound) {
			t.Errorf("SaveResolution: err = %v", err)
		}
	})

	t.Run("save result is atomic", func(t *testing.T) {
		r := domain.CollectResult{Target: "h", At: t0,
			Metrics: []domain.Metric{metric("h", "cpu", 1, t0, map[string]string{"new": "series"})},
			Changes: []domain.ChangeEvent{{Kind: domain.ChangeDeploy}},
			Logs:    []domain.LogEvent{{Message: "m"}}}
		for _, table := range []string{"metrics_raw", "series", "changes", "logs"} {
			undo := failOn(t, s, "INSERT", table)
			if err := s.SaveResult(ctx, r); err == nil {
				t.Errorf("%s fails: want error", table)
			}
			undo()
			if n := count(t, s, "metrics_raw") + count(t, s, "changes") + count(t, s, "logs") + count(t, s, "series"); n != 0 {
				t.Fatalf("%s fails: %d rows persisted", table, n)
			}
		}
		// a series id created in a rolled-back tx must not be cached
		s.mu.Lock()
		cached := len(s.series)
		s.mu.Unlock()
		if cached != 0 {
			t.Errorf("series cache has %d entries after rollbacks", cached)
		}
		save(t, s, r)
		if got, _ := s.LatestMetrics(ctx, "h"); len(got) != 1 {
			t.Errorf("save after rollbacks = %+v", got)
		}
	})

	t.Run("rollup is atomic", func(t *testing.T) {
		for _, f := range []struct{ op, table string }{
			{"INSERT", "metrics_5m"}, {"INSERT", "rollup_state"}, {"INSERT", "metrics_1h"},
		} {
			undo := failOn(t, s, f.op, f.table)
			if err := s.Rollup(ctx, t0.Add(2*time.Hour)); err == nil {
				t.Errorf("%s %s fails: want error", f.op, f.table)
			}
			undo()
			if n := count(t, s, "metrics_5m") + count(t, s, "metrics_1h") + count(t, s, "rollup_state"); n != 0 {
				t.Fatalf("%s %s fails: %d rollup rows persisted", f.op, f.table, n)
			}
		}
		if err := s.Rollup(ctx, t0.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("retention is atomic", func(t *testing.T) {
		r := domain.Retention{Raw: time.Minute, Rollup5m: time.Minute, Rollup1h: time.Minute, Changes: time.Minute, EvidenceBlobs: time.Minute}
		now := t0.Add(365 * 24 * time.Hour)
		if err := s.SaveContext(ctx, domain.IncidentContext{Incident: domain.Incident{ID: id}, CreatedAt: t0}); err != nil {
			t.Fatal(err)
		}
		before := count(t, s, "metrics_raw")
		for _, table := range []string{"metrics_raw", "metrics_5m", "metrics_1h", "changes", "logs", "incident_context"} {
			undo := failOn(t, s, "DELETE", table)
			if err := s.ApplyRetention(ctx, now, r); err == nil || !strings.Contains(err.Error(), "retention") {
				t.Errorf("%s delete fails: err = %v", table, err)
			}
			undo()
			if got := count(t, s, "metrics_raw"); got != before {
				t.Fatalf("%s delete fails: metrics_raw %d -> %d (not rolled back)", table, before, got)
			}
		}
		if err := s.ApplyRetention(ctx, now, r); err != nil {
			t.Fatal(err)
		}
		if n := count(t, s, "metrics_raw") + count(t, s, "incident_context"); n != 0 {
			t.Errorf("rows left after retention = %d", n)
		}
	})
}
