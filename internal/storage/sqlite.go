// Package storage implements domain.Store on top of pure Go SQLite
// (modernc.org/sqlite, no CGO).
//
// Layout:
//   - series: one row per metric identity (target + name + canonical JSON labels)
//   - metrics_raw / metrics_5m / metrics_1h: raw samples and closed-bucket rollups
//   - changes, logs: change events and error log lines (time-bounded)
//   - incidents, incident_alerts, incident_messages, resolutions: never deleted
//   - incident_context: frozen analysis context JSON, deleted after
//     Retention.EvidenceBlobs
//   - notify_marks: last-notified time per notification key, deleted after
//     Retention.Changes
//
// Concurrency: all writes go through a single-connection writer pool (writes
// are serialised in Go, no SQLITE_BUSY between our own writers); reads use a
// small separate read-only pool, which WAL lets run alongside the writer.
// All timestamps are stored as unix milliseconds (UTC).
package storage

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var _ domain.Store = (*SQLite)(nil)

const (
	defaultOpTimeout   = 10 * time.Second
	maintenanceTimeout = 2 * time.Minute
	// migrateTimeout bounds the pending migrations of Open. Migration 0004
	// rewrites metrics_raw once: about 22 s for 10M rows (900 series, 48h) on
	// an SSD; expect 2-5x on a cloud VM disk.
	migrateTimeout         = 10 * time.Minute
	busyTimeoutMillis      = 5000
	readPoolSize           = 2
	maxLogsPerResult       = 200
	maxLogRows             = 50000
	maxLogMessageBytes     = 4096
	defaultRecentLogsLimit = 100
	defaultSimilarLimit    = 3
)

// SQLite is the domain.Store implementation. Safe for concurrent use.
type SQLite struct {
	w      *sql.DB // single writer connection
	r      *sql.DB // read-only pool
	logger *slog.Logger

	mu     sync.Mutex
	series map[seriesKey]seriesEntry // cache of series ids and stored units
}

// seriesEntry is a cached series row: its id and the unit stored for it.
type seriesEntry struct {
	id   int64
	unit string
}

type seriesKey struct {
	target, name, labels string
}

// Open opens (creating if needed) the database at path, enables WAL and
// applies embedded migrations.
func Open(ctx context.Context, path string, logger *slog.Logger) (*SQLite, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if path == "" {
		return nil, errors.New("storage: empty database path")
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("storage: create data dir: %w", err)
		}
	}
	common := "_pragma=busy_timeout(" + strconv.Itoa(busyTimeoutMillis) + ")" +
		"&_pragma=synchronous(NORMAL)&_pragma=cache_size(-2000)&_pragma=temp_store(MEMORY)"
	wdsn := "file:" + path + "?" + common + "&_pragma=journal_mode(WAL)&_txlock=immediate"
	w, err := sql.Open("sqlite", wdsn)
	if err != nil {
		return nil, fmt.Errorf("storage: open writer: %w", err)
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)

	octx, cancel := withTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := w.PingContext(octx); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("storage: ping: %w", err)
	}
	mctx, mcancel := withTimeout(ctx, migrateTimeout)
	defer mcancel()
	if err := migrate(mctx, w, logger); err != nil {
		_ = w.Close()
		return nil, err
	}

	r, err := sql.Open("sqlite", "file:"+path+"?"+common+"&_pragma=query_only(1)")
	if err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("storage: open reader: %w", err)
	}
	r.SetMaxOpenConns(readPoolSize)
	r.SetMaxIdleConns(readPoolSize)
	if err := r.PingContext(octx); err != nil {
		_ = w.Close()
		_ = r.Close()
		return nil, fmt.Errorf("storage: ping reader: %w", err)
	}
	return &SQLite{w: w, r: r, logger: logger, series: map[seriesKey]seriesEntry{}}, nil
}

// Close closes both pools.
func (s *SQLite) Close() error {
	return errors.Join(s.r.Close(), s.w.Close())
}

// ---------------------------------------------------------------------------
// migrations
// ---------------------------------------------------------------------------

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("storage: read migrations: %w", err)
	}
	var out []migration
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(name, "_")
		if !ok {
			return nil, fmt.Errorf("storage: migration %q: missing version prefix", name)
		}
		v, err := strconv.Atoi(prefix)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("storage: migration %q: bad version", name)
		}
		b, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, fmt.Errorf("storage: read migration %q: %w", name, err)
		}
		out = append(out, migration{version: v, name: name, sql: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i := 1; i < len(out); i++ {
		if out[i].version == out[i-1].version {
			return nil, fmt.Errorf("storage: duplicate migration version %d", out[i].version)
		}
	}
	return out, nil
}

// migrate applies the pending embedded migrations, each in its own
// transaction. Each one is logged at Info before ("migration start", with the
// database size, an estimate of the raw rows to rewrite and the free disk it
// needs) and after ("migration done", with its duration): migration 0004
// rewrites metrics_raw and takes about 22 s for 10M rows on an SSD, during
// which the daemon would otherwise log nothing.
func migrate(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("storage: create schema_migrations: %w", err)
	}
	var current int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("storage: read schema version: %w", err)
	}
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	for _, m := range ms {
		if m.version <= current {
			continue
		}
		dbBytes, rows := migrationEstimate(ctx, db)
		logger.Info("storage: migration start", "version", m.version, "name", m.name,
			"db_bytes", dbBytes, "raw_rows_estimate", rows,
			"free_space_hint", fmt.Sprintf("needs about %d MiB free (about the database size) while it runs; "+
				"the file does not shrink afterwards without VACUUM", dbBytes>>20))
		started := time.Now()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("storage: begin migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("storage: apply migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, time.Now().UnixMilli()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("storage: record migration %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("storage: commit migration %s: %w", m.name, err)
		}
		logger.Info("storage: migration done", "version", m.version, "name", m.name,
			"duration", time.Since(started).Round(time.Millisecond))
	}
	return nil
}

// migrationEstimate returns the database size in bytes and a cheap estimate
// of the metrics_raw row count (-1 when unknown). The estimate reads only the
// two ends of the rowid b-tree, so it is exact enough for a rowid table (the
// layout before migration 0004) and unknown afterwards (WITHOUT ROWID) or
// when the table does not exist yet. Errors only lose the estimate.
func migrationEstimate(ctx context.Context, db *sql.DB) (dbBytes, rawRows int64) {
	var pages, pageSize int64
	if err := db.QueryRowContext(ctx, `SELECT page_count, page_size FROM pragma_page_count(), pragma_page_size()`).Scan(&pages, &pageSize); err == nil {
		dbBytes = pages * pageSize
	}
	rawRows = -1
	var lo, hi sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MIN(rowid), MAX(rowid) FROM metrics_raw`).Scan(&lo, &hi); err == nil {
		rawRows = 0
		if lo.Valid && hi.Valid {
			rawRows = hi.Int64 - lo.Int64 + 1
		}
	}
	return dbBytes, rawRows
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// withTimeout applies d only when ctx has no deadline of its own.
func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

// canonicalLabels returns the canonical JSON form of labels ("{}" when empty).
// encoding/json sorts map keys, which makes the output canonical.
func canonicalLabels(l map[string]string) (string, error) {
	if len(l) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(l)
	if err != nil {
		return "", fmt.Errorf("marshal labels: %w", err)
	}
	return string(b), nil
}

func parseLabels(s string) (map[string]string, error) {
	if s == "" || s == "{}" {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("unmarshal labels: %w", err)
	}
	return m, nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}
