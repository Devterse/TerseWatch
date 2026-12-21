package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// Pending migrations are logged at Info before and after, so a long rewrite
// (0004: ~22 s for 10M rows) is visible in journalctl; an up-to-date DB logs
// nothing.
func TestMigrationsAreLogged(t *testing.T) {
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
	seed = append(seed,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (1, 1), (2, 2), (3, 3)`,
		`INSERT INTO series (id, target, name, labels, unit) VALUES (1, 'h', 'cpu', '{}', '%')`,
		`INSERT INTO metrics_raw (series_id, ts, value) VALUES (1, 1, 1), (1, 2, 2), (1, 3, 3)`,
	)
	for _, q := range seed {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, logs := openLoggedAt(t, path)
	out := logs.String()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var start, done string
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.Contains(l, "storage: migration start"):
			start = l
		case strings.Contains(l, "storage: migration done"):
			done = l
		}
	}
	for _, want := range []string{"level=INFO", "version=4", "raw_rows_estimate=3", "db_bytes=", "free_space_hint=", "without VACUUM"} {
		if !strings.Contains(start, want) {
			t.Errorf("migration start line %q lacks %q", start, want)
		}
	}
	for _, want := range []string{"level=INFO", "version=4", "duration="} {
		if !strings.Contains(done, want) {
			t.Errorf("migration done line %q lacks %q", done, want)
		}
	}
	if n := countLines(out, "storage: migration start"); n != 1 {
		t.Errorf("migration start logged %d times, want 1 (only 0004 pending)", n)
	}

	s2, logs2 := openLoggedAt(t, path)
	defer s2.Close()
	if strings.Contains(logs2.String(), "migration") {
		t.Errorf("up-to-date DB logged a migration:\n%s", logs2.String())
	}
}
