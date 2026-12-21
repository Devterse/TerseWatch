package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

const (
	bucket5m = int64(5 * time.Minute / time.Millisecond)
	bucket1h = int64(time.Hour / time.Millisecond)

	watermark5m = "5m"
	watermark1h = "1h"
)

func floorMS(v, step int64) int64 { return v - v%step }

// Late-data re-roll windows. Each Rollup re-aggregates this much before the
// level's watermark (INSERT OR REPLACE from the source rows, so it is
// idempotent), which picks up raw samples stored after their 5m bucket was
// first rolled up (e.g. a slow collect that started before a bucket boundary
// and was saved after the rollup tick). 15 minutes is far above any collect
// timeout. The 1h level re-rolls one hour so every hour holding a re-rolled 5m
// bucket is rebuilt. Retention never deletes source rows inside these windows.
const (
	reroll5m = int64(15 * time.Minute / time.Millisecond)
	reroll1h = bucket1h
)

// Rollup aggregates closed buckets only: raw -> 5m for buckets ending at or
// before now, then 5m -> 1h for hours whose 5m buckets are all rolled up.
// Progress is tracked with per-level watermarks; each call also re-aggregates
// the last reroll5m / reroll1h before the watermarks so late samples (stored
// after their bucket closed, with a timestamp at most reroll5m before the
// watermark) are included. Repeated calls are idempotent and cheap.
func (s *SQLite) Rollup(ctx context.Context, now time.Time) error {
	ctx, cancel := withTimeout(ctx, maintenanceTimeout)
	defer cancel()
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: rollup: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Every query below reaches the metric tables through series ids: their
	// only index is the (series_id, ts|bucket) primary key, so a time range is
	// read as one primary-key range per series ("series CROSS JOIN" fixes the
	// join order so SQLite never scans the whole table).
	w5, err := s.rollupLevel(ctx, tx, rollupSpec{
		name: watermark5m, step: bucket5m, reroll: reroll5m,
		minSQL:  `SELECT MIN((SELECT MIN(ts) FROM metrics_raw WHERE series_id = s.id)) FROM series s`,
		lastSQL: `SELECT MAX((SELECT MAX(bucket) FROM metrics_5m WHERE series_id = s.id AND bucket < ?)) FROM series s`,
		insertSQL: `INSERT OR REPLACE INTO metrics_5m (series_id, bucket, avg, min, max, count)
		 SELECT r.series_id, (r.ts / 300000) * 300000 AS b, AVG(r.value), MIN(r.value), MAX(r.value), COUNT(*)
		 FROM series s CROSS JOIN metrics_raw r ON r.series_id = s.id
		 WHERE r.ts >= ? AND r.ts < ? GROUP BY r.series_id, b`,
	}, floorMS(ms(now), bucket5m))
	if err != nil {
		return fmt.Errorf("storage: rollup 5m: %w", err)
	}
	if w5 > 0 {
		if _, err := s.rollupLevel(ctx, tx, rollupSpec{
			name: watermark1h, step: bucket1h, reroll: reroll1h,
			minSQL:  `SELECT MIN((SELECT MIN(bucket) FROM metrics_5m WHERE series_id = s.id)) FROM series s`,
			lastSQL: `SELECT MAX((SELECT MAX(bucket) FROM metrics_1h WHERE series_id = s.id AND bucket < ?)) FROM series s`,
			insertSQL: `INSERT OR REPLACE INTO metrics_1h (series_id, bucket, avg, min, max, count)
			 SELECT f.series_id, (f.bucket / 3600000) * 3600000 AS b, SUM(f.avg * f.count) / SUM(f.count), MIN(f.min), MAX(f.max), SUM(f.count)
			 FROM series s CROSS JOIN metrics_5m f ON f.series_id = s.id
			 WHERE f.bucket >= ? AND f.bucket < ? GROUP BY f.series_id, b`,
		}, floorMS(w5, bucket1h)); err != nil {
			return fmt.Errorf("storage: rollup 1h: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: rollup: commit: %w", err)
	}
	return nil
}

// rollupSpec describes one rollup level.
type rollupSpec struct {
	name         string // rollup_state key
	step, reroll int64  // bucket size and late-data re-roll window (ms)
	// minSQL returns the first source timestamp (NULL when there is none).
	minSQL string
	// lastSQL returns the newest destination bucket strictly before its one
	// argument (NULL when there is none).
	lastSQL string
	// insertSQL aggregates the source rows in [?, ?) into the destination.
	insertSQL string
}

// rollupLevel aggregates [watermark-reroll, end) with sp.insertSQL and
// advances the watermark to end. Returns the resulting watermark (0 if there
// is no data).
//
// A watermark later than end can only come from an earlier tick whose clock
// was ahead (VM snapshot restore, a stepped RTC/NTP clock, `date -s`). Left
// alone it would stop this level until real time caught up with it, and raw
// retention would then delete samples that were never rolled up. So it is
// clamped back to end and the level re-aggregates from its newest bucket
// before end (or the re-roll window, whichever is earlier); this is logged at
// Error once, since the clamped watermark is written immediately.
func (s *SQLite) rollupLevel(ctx context.Context, tx *sql.Tx, sp rollupSpec, end int64) (int64, error) {
	var w int64
	err := tx.QueryRowContext(ctx, `SELECT watermark FROM rollup_state WHERE name = ?`, sp.name).Scan(&w)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read watermark: %w", err)
	}
	start := w - sp.reroll
	clamped := false
	switch {
	case w == 0:
		var first sql.NullInt64
		if err := tx.QueryRowContext(ctx, sp.minSQL).Scan(&first); err != nil {
			return 0, fmt.Errorf("find first sample: %w", err)
		}
		if !first.Valid {
			return 0, nil // nothing to roll up yet
		}
		w = floorMS(first.Int64, sp.step)
		start = w
	case w > end:
		var last sql.NullInt64
		if err := tx.QueryRowContext(ctx, sp.lastSQL, end).Scan(&last); err != nil {
			return 0, fmt.Errorf("find last rolled bucket: %w", err)
		}
		start = end - sp.reroll
		if last.Valid && last.Int64 < start {
			start = last.Int64
		}
		s.logger.Error("storage: rollup watermark is in the future; clock moved backwards? resetting it to now",
			"level", sp.name, "watermark", fromMS(w), "now", fromMS(end), "reaggregate_from", fromMS(start))
		w = end
		clamped = true
	}
	if start < end {
		if _, err := tx.ExecContext(ctx, sp.insertSQL, start, end); err != nil {
			return 0, fmt.Errorf("aggregate: %w", err)
		}
	}
	if end <= w && !clamped {
		return w, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO rollup_state (name, watermark) VALUES (?, ?)
		ON CONFLICT (name) DO UPDATE SET watermark = excluded.watermark`, sp.name, end); err != nil {
		return 0, fmt.Errorf("write watermark: %w", err)
	}
	return end, nil
}

// ApplyRetention deletes data older than the retention policy, relative to
// now. A zero duration keeps that category forever.
//
//   - metrics_raw older than r.Raw (never data not yet rolled up to 5m, nor
//     the late-data re-roll window before the 5m watermark; nothing at all
//     while that watermark is later than now, see rollupLevel)
//   - metrics_5m older than r.Rollup5m (never buckets not yet rolled up to 1h,
//     nor the re-roll window before the 1h watermark)
//   - metrics_1h older than r.Rollup1h
//   - changes and notify_marks (LastNotified) older than r.Changes
//   - logs older than r.Raw, and in any case beyond the newest 50,000 rows
//   - incident_context blobs created before now-r.EvidenceBlobs
//
// incidents, incident_alerts, incident_messages and resolutions are never
// deleted. The metric tables are deleted per series id (series rows are never
// deleted), which is a primary-key range delete for each series.
func (s *SQLite) ApplyRetention(ctx context.Context, now time.Time, r domain.Retention) error {
	ctx, cancel := withTimeout(ctx, maintenanceTimeout)
	defer cancel()
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: retention: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	wm := func(name string) (int64, error) {
		var w int64
		err := tx.QueryRowContext(ctx, `SELECT watermark FROM rollup_state WHERE name = ?`, name).Scan(&w)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return w, err
	}
	w5, err := wm(watermark5m)
	if err != nil {
		return fmt.Errorf("storage: retention: watermark: %w", err)
	}
	w1, err := wm(watermark1h)
	if err != nil {
		return fmt.Errorf("storage: retention: watermark: %w", err)
	}

	type step struct {
		name      string
		keep      time.Duration
		query     string
		guard     int64 // upper bound for the cutoff (0 = none)
		guarded   bool
		guardFrom int64 // the watermark the guard derives from
	}
	steps := []step{
		{"metrics_raw", r.Raw, `DELETE FROM metrics_raw WHERE series_id IN (SELECT id FROM series) AND ts < ?`, w5 - reroll5m, true, w5},
		{"metrics_5m", r.Rollup5m, `DELETE FROM metrics_5m WHERE series_id IN (SELECT id FROM series) AND bucket < ?`, w1 - reroll1h, true, w1},
		{"metrics_1h", r.Rollup1h, `DELETE FROM metrics_1h WHERE series_id IN (SELECT id FROM series) AND bucket < ?`, 0, false, 0},
		{"changes", r.Changes, `DELETE FROM changes WHERE at < ?`, 0, false, 0},
		{"notify_marks", r.Changes, `DELETE FROM notify_marks WHERE at < ?`, 0, false, 0},
		{"logs", r.Raw, `DELETE FROM logs WHERE at < ?`, 0, false, 0},
		{"incident_context", r.EvidenceBlobs, `DELETE FROM incident_context WHERE created_at < ?`, 0, false, 0},
	}
	for _, st := range steps {
		if st.keep <= 0 {
			continue
		}
		cutoff := ms(now.Add(-st.keep))
		if st.guarded {
			if st.guardFrom > ms(now) {
				// The watermark is ahead of the clock (see rollupLevel), so
				// it no longer says which rows were rolled up: delete
				// nothing until Rollup has reset it.
				s.logger.Warn("storage: retention skipped: rollup watermark is in the future",
					"table", st.name, "watermark", fromMS(st.guardFrom), "now", now.UTC())
				continue
			}
			if cutoff > st.guard {
				cutoff = st.guard // keep data that has not been rolled up yet
			}
		}
		res, err := tx.ExecContext(ctx, st.query, cutoff)
		if err != nil {
			return fmt.Errorf("storage: retention %s: %w", st.name, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			s.logger.Debug("storage: retention", "table", st.name, "deleted", n)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM logs WHERE id <= (SELECT id FROM logs ORDER BY id DESC LIMIT 1 OFFSET ?)`, maxLogRows); err != nil {
		return fmt.Errorf("storage: retention logs cap: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: retention: commit: %w", err)
	}
	return nil
}
