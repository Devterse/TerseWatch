package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

func TestOpenReopenMigrationsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tw.db")
	ctx := context.Background()
	s, err := Open(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	save(t, s, domain.CollectResult{Target: "h", At: t0, Metrics: []domain.Metric{metric("h", "cpu", 1, t0, nil)}})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path, nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	var n int
	if err := s.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	ms, _ := loadMigrations()
	if n != len(ms) {
		t.Fatalf("schema_migrations rows = %d, want %d", n, len(ms))
	}
	var mode string
	if err := s.w.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	got, err := s.LatestMetrics(ctx, "h")
	if err != nil || len(got) != 1 {
		t.Fatalf("LatestMetrics after reopen = %v, %v", got, err)
	}
}

func TestMigrationsKeepVersionOnExistingDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tw.db")
	ctx := context.Background()
	ms, err := loadMigrations()
	if err != nil || len(ms) == 0 {
		t.Fatalf("loadMigrations = %v, %v", ms, err)
	}
	for i := 1; i < len(ms); i++ {
		if ms[i].version <= ms[i-1].version {
			t.Fatalf("migrations not sorted: %+v", ms)
		}
	}
	latest := ms[len(ms)-1].version

	s, err := Open(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	var appliedAt int64
	if err := s.r.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = ?`, latest).Scan(&appliedAt); err != nil {
		t.Fatal(err)
	}
	// A future version recorded by a newer binary must not make us re-run or fail.
	exec(t, s, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, 1)`, latest+100)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		s, err = Open(ctx, path, nil)
		if err != nil {
			t.Fatalf("reopen #%d: %v", i, err)
		}
		var maxV, n int
		var at int64
		if err := s.r.QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations`).Scan(&maxV, &n); err != nil {
			t.Fatal(err)
		}
		if err := s.r.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = ?`, latest).Scan(&at); err != nil {
			t.Fatal(err)
		}
		if maxV != latest+100 || n != len(ms)+1 || at != appliedAt {
			t.Errorf("reopen #%d: max=%d rows=%d applied_at=%d (want %d, %d, %d)", i, maxV, n, at, latest+100, len(ms)+1, appliedAt)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateFailsOnConflictingSchema(t *testing.T) {
	// A pre-existing table with the same name as one the first migration
	// creates makes the migration fail, rolls it back and is reported.
	path := filepath.Join(t.TempDir(), "tw.db")
	s, err := Open(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, s, `DELETE FROM schema_migrations`)
	s.Close()
	if s2, err := Open(context.Background(), path, nil); err == nil {
		s2.Close()
		t.Fatal("re-applying migration over existing tables: want error")
	} else if !strings.Contains(err.Error(), "apply migration") {
		t.Errorf("err = %v", err)
	}
}

func TestMigrationFromSchemaV1(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")

	// Build a DB exactly as the previous binary (schema v1 only) left it.
	v1, err := migrationsFS.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`,
		string(v1),
		`INSERT INTO schema_migrations (version, applied_at) VALUES (1, 42)`,
		`INSERT INTO series (id, target, name, labels, unit) VALUES (7, 'h', 'disk', '{"path":"/"}', '%')`,
		`INSERT INTO metrics_raw (series_id, ts, value) VALUES (7, ` + strconv.FormatInt(ms(t0), 10) + `, 55)`,
		`INSERT INTO incidents (root_cause, rule, status, started_at) VALUES ('db', 'r', 'open', 1)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q[:min(40, len(q))], err)
		}
	}
	var hasMarks int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'notify_marks'`).Scan(&hasMarks); err != nil || hasMarks != 0 {
		t.Fatalf("v1 DB already has notify_marks: %d, %v", hasMarks, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path, nil)
	if err != nil {
		t.Fatalf("Open v1 DB: %v", err)
	}
	defer s.Close()

	var v1At int64
	var maxV int
	if err := s.r.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 1`).Scan(&v1At); err != nil || v1At != 42 {
		t.Errorf("v1 applied_at = %d, %v (v1 must not be re-applied)", v1At, err)
	}
	if err := s.r.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxV); err != nil || maxV < 2 {
		t.Errorf("schema version = %d, %v; want >= 2", maxV, err)
	}
	// new table works
	if err := s.SetLastNotified(ctx, "k", t0); err != nil {
		t.Fatalf("SetLastNotified on migrated DB: %v", err)
	}
	if got, err := s.LastNotified(ctx, "k"); err != nil || !got.Equal(t0) {
		t.Errorf("LastNotified = %v, %v", got, err)
	}
	// old data kept
	latest, err := s.LatestMetrics(ctx, "h")
	if err != nil || len(latest) != 1 || latest[0].Value != 55 || latest[0].Unit != "%" || latest[0].Labels["path"] != "/" {
		t.Errorf("latest after migration = %+v, %v", latest, err)
	}
	if inc, err := s.GetIncident(ctx, 1); err != nil || inc.RootCause != "db" {
		t.Errorf("incident after migration = %+v, %v", inc, err)
	}
	// existing series is reused, not duplicated
	save(t, s, domain.CollectResult{Target: "h", At: t0.Add(time.Minute), Metrics: []domain.Metric{
		metric("h", "disk", 56, t0.Add(time.Minute), map[string]string{"path": "/"}),
	}})
	if n := count(t, s, "series"); n != 1 {
		t.Errorf("series rows = %d, want 1", n)
	}
}

// Migration 0003 removes duplicates already stored by older binaries and
// keeps the oldest row of each.
func TestMigration0003DedupesChanges(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v2.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	seed := []string{`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`}
	for v, name := range []string{"0001_init.sql", "0002_notify_marks.sql"} {
		b, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		seed = append(seed, string(b), `INSERT INTO schema_migrations (version, applied_at) VALUES (`+strconv.Itoa(v+1)+`, 1)`)
	}
	at := strconv.FormatInt(ms(t0), 10)
	seed = append(seed,
		`INSERT INTO changes (id, target, kind, at, detail) VALUES (1, 'app', 'deploy', `+at+`, '{"version":"v2"}')`,
		`INSERT INTO changes (id, target, kind, at, detail) VALUES (2, 'app', 'deploy', `+at+`, '{"version":"v2"}')`,
		`INSERT INTO changes (id, target, kind, at, detail) VALUES (3, 'app', 'deploy', `+at+`, '{"version":"v2"}')`,
		`INSERT INTO changes (id, target, kind, at, detail) VALUES (4, 'app', 'deploy', `+at+`, '{"version":"v3"}')`,
		`INSERT INTO changes (id, target, kind, at, detail) VALUES (5, 'app', 'process_restart', `+at+`, '{}')`,
		`INSERT INTO changes (id, target, kind, at, detail) VALUES (6, 'app', 'process_restart', `+at+`, '{}')`,
	)
	for _, q := range seed {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q[:min(40, len(q))], err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path, nil)
	if err != nil {
		t.Fatalf("Open v2 DB: %v", err)
	}
	defer s.Close()
	if n := scalarInt(t, s, `SELECT COUNT(*) FROM changes`); n != 3 {
		t.Errorf("changes after migration = %d, want 3", n)
	}
	if ids := scalarInt(t, s, `SELECT SUM(id) FROM changes`); ids != 1+4+5 {
		t.Errorf("kept ids sum = %d, want oldest rows 1,4,5", ids)
	}
	// and new duplicates are ignored afterwards
	save(t, s, domain.CollectResult{Target: "app", At: t0, Changes: []domain.ChangeEvent{
		{Kind: domain.ChangeDeploy, At: t0, Detail: map[string]string{"version": "v2"}},
	}})
	if n := scalarInt(t, s, `SELECT COUNT(*) FROM changes`); n != 3 {
		t.Errorf("changes after re-save = %d, want 3", n)
	}
}

// Migration 0004 rebuilds metrics_raw as a WITHOUT ROWID table keyed by
// (series_id, ts) on a DB left at schema v3: every sample is kept, a
// duplicated (series, ts) keeps its latest stored row, and the dropped
// indexes are gone.
func TestMigration0004CompactsMetricTables(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v3.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	seed := []string{`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`}
	for _, name := range []string{"0001_init.sql", "0002_notify_marks.sql", "0003_changes_unique.sql"} {
		b, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		seed = append(seed, string(b))
	}
	at := func(d time.Duration) string { return strconv.FormatInt(ms(t0.Add(d)), 10) }
	seed = append(seed,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (1, 1), (2, 2), (3, 3)`,
		`INSERT INTO series (id, target, name, labels, unit) VALUES (1, 'h', 'cpu', '{}', '%'), (2, 'h', 'mem', '{}', '%')`,
		// Inserted out of key order; (1, t0+1m) is stored twice, 7 then 9.
		`INSERT INTO metrics_raw (series_id, ts, value) VALUES
			(2, `+at(0)+`, 40), (1, `+at(time.Minute)+`, 7), (1, `+at(0)+`, 5),
			(2, `+at(time.Minute)+`, 41), (1, `+at(time.Minute)+`, 9), (1, `+at(2*time.Minute)+`, 11)`,
		`INSERT INTO metrics_5m (series_id, bucket, avg, min, max, count) VALUES (1, `+at(-time.Hour)+`, 3, 3, 3, 1)`,
		`INSERT INTO metrics_1h (series_id, bucket, avg, min, max, count) VALUES (1, `+at(-2*time.Hour)+`, 2, 2, 2, 1)`,
	)
	for _, q := range seed {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q[:min(40, len(q))], err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path, nil)
	if err != nil {
		t.Fatalf("Open v3 DB: %v", err)
	}
	defer s.Close()

	if v := scalarInt(t, s, `SELECT MAX(version) FROM schema_migrations`); v < 4 {
		t.Errorf("schema version = %d, want >= 4", v)
	}
	var ddl string
	if err := s.r.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'metrics_raw'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ddl, "WITHOUT ROWID") || !strings.Contains(ddl, "PRIMARY KEY (series_id, ts)") {
		t.Errorf("metrics_raw DDL = %s", ddl)
	}
	if n := scalarInt(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN
		('metrics_raw_series_ts', 'metrics_raw_ts', 'metrics_5m_bucket', 'metrics_1h_bucket')`); n != 0 {
		t.Errorf("%d dropped indexes still exist", n)
	}
	if n := scalarInt(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'metrics_raw_v4'`); n != 0 {
		t.Error("temporary table metrics_raw_v4 left behind")
	}

	cpu, err := s.MetricSeries(ctx, "h", "cpu", domain.GranRaw, t0.Add(-time.Hour), t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{5, 9, 11}
	if len(cpu) != len(want) {
		t.Fatalf("cpu after migration = %+v, want values %v", cpu, want)
	}
	for i, p := range cpu {
		if p.Value != want[i] || p.Count != 1 || !p.At.Equal(t0.Add(time.Duration(i)*time.Minute)) {
			t.Errorf("cpu[%d] = %+v, want %v at t0+%dm", i, p, want[i], i)
		}
	}
	if n := count(t, s, "metrics_raw"); n != 5 {
		t.Errorf("metrics_raw = %d rows, want 5 (6 stored, one duplicate key)", n)
	}
	if n := count(t, s, "metrics_5m") + count(t, s, "metrics_1h"); n != 2 {
		t.Errorf("rollup rows = %d, want 2", n)
	}

	// The migrated table takes new samples; a repeated key replaces its value.
	save(t, s, domain.CollectResult{Target: "h", At: t0.Add(2 * time.Minute), Metrics: []domain.Metric{
		metric("h", "cpu", 12, t0.Add(2*time.Minute), nil), metric("h", "cpu", 13, t0.Add(3*time.Minute), nil),
	}})
	latest, err := s.LatestMetrics(ctx, "h")
	if err != nil || len(latest) != 2 || latest[0].Name != "cpu" || latest[0].Value != 13 {
		t.Errorf("latest after save = %+v, %v", latest, err)
	}
	if v := scalarInt(t, s, `SELECT value FROM metrics_raw WHERE series_id = 1 AND ts = ?`, ms(t0.Add(2*time.Minute))); v != 12 {
		t.Errorf("replaced sample = %d, want 12", v)
	}
}
