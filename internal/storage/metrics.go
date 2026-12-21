package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/textutil"
)

// SaveResult stores metrics, change events and logs of one collect call in a
// single transaction. CollectResult.Up (when set) is stored as metric
// domain.MetricUp (1 = up, 0 = down). Zero timestamps default to r.At and
// empty targets to r.Target. Non-finite metric values are skipped. A raw
// sample is identified by (series, timestamp): a second sample of the same
// series and timestamp replaces the first. Change events are idempotent: an
// event equal to a stored one (same target, kind, at and detail) is not
// stored again, so replayed events (deploy marks re-read after a restart)
// never duplicate. At most 200 log lines per result are stored and each
// message is truncated to 4 KiB.
func (s *SQLite) SaveResult(ctx context.Context, r domain.CollectResult) error {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()

	if WritesNothing(r) {
		return nil
	}
	metrics := resultMetrics(r)

	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: save result %s: begin: %w", r.Target, err)
	}
	defer func() { _ = tx.Rollback() }()

	newSeries := map[seriesKey]seriesEntry{}
	if err := s.saveMetrics(ctx, tx, r, metrics, newSeries); err != nil {
		return err
	}
	if err := saveChanges(ctx, tx, r); err != nil {
		return err
	}
	if err := saveLogs(ctx, tx, r, s.capLogs(r)); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: save result %s: commit: %w", r.Target, err)
	}
	s.publishSeries(newSeries)
	return nil
}

// resultMetrics returns r.Metrics plus, when r.Up is set, the domain.MetricUp
// sample (1 = up, 0 = down). r.Metrics is never modified.
// WritesNothing reports whether SaveResult returns early for r without
// touching the database: no metrics, no up flag (stored as the up metric), no
// change events and no logs. It is the one definition of an "empty result";
// callers that must agree with SaveResult (self-health counting writes,
// the collector scheduler dropping empty late results) should use it rather
// than mirror it.
func WritesNothing(r domain.CollectResult) bool { return r.Empty() }

func resultMetrics(r domain.CollectResult) []domain.Metric {
	if r.Up == nil {
		return r.Metrics
	}
	v := 0.0
	if *r.Up {
		v = 1
	}
	return append(append([]domain.Metric(nil), r.Metrics...),
		domain.Metric{Target: r.Target, Name: domain.MetricUp, Value: v, At: r.At})
}

// targetAt applies SaveResult's defaults to one item of r: an empty target
// becomes r.Target and a zero time becomes r.At.
func targetAt(r domain.CollectResult, target string, at time.Time) (string, time.Time) {
	if target == "" {
		target = r.Target
	}
	if at.IsZero() {
		at = r.At
	}
	return target, at
}

// saveMetrics stores the finite, named metrics in tx (a repeated series and
// timestamp replaces the stored value). Series created in tx are recorded in
// newSeries.
func (s *SQLite) saveMetrics(ctx context.Context, tx *sql.Tx, r domain.CollectResult, metrics []domain.Metric, newSeries map[seriesKey]seriesEntry) error {
	if len(metrics) == 0 {
		return nil
	}
	ins, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO metrics_raw (series_id, ts, value) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("storage: save result %s: prepare: %w", r.Target, err)
	}
	defer ins.Close()
	for _, m := range metrics {
		if math.IsNaN(m.Value) || math.IsInf(m.Value, 0) || m.Name == "" {
			continue
		}
		target, at := targetAt(r, m.Target, m.At)
		id, err := s.seriesID(ctx, tx, target, m.Name, m.Labels, m.Unit, newSeries)
		if err != nil {
			return fmt.Errorf("storage: save result %s: %w", r.Target, err)
		}
		if _, err := ins.ExecContext(ctx, id, ms(at), m.Value); err != nil {
			return fmt.Errorf("storage: insert metric %s/%s: %w", target, m.Name, err)
		}
	}
	return nil
}

// saveChanges stores r.Changes in tx; an event equal to a stored one is
// ignored.
func saveChanges(ctx context.Context, tx *sql.Tx, r domain.CollectResult) error {
	for _, c := range r.Changes {
		target, at := targetAt(r, c.Target, c.At)
		detail := []byte("{}")
		if len(c.Detail) > 0 {
			var err error
			if detail, err = json.Marshal(c.Detail); err != nil {
				return fmt.Errorf("storage: marshal change detail: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO changes (target, kind, at, detail) VALUES (?, ?, ?, ?)`,
			target, string(c.Kind), ms(at), string(detail)); err != nil {
			return fmt.Errorf("storage: insert change %s/%s: %w", target, c.Kind, err)
		}
	}
	return nil
}

// capLogs returns the newest maxLogsPerResult lines of r.Logs, logging a
// warning when lines are dropped.
func (s *SQLite) capLogs(r domain.CollectResult) []domain.LogEvent {
	logs := r.Logs
	if len(logs) > maxLogsPerResult {
		s.logger.Warn("storage: dropping excess log lines", "target", r.Target,
			"received", len(logs), "kept", maxLogsPerResult)
		logs = logs[len(logs)-maxLogsPerResult:]
	}
	return logs
}

// saveLogs stores logs in tx with template and message truncated to
// maxLogMessageBytes.
func saveLogs(ctx context.Context, tx *sql.Tx, r domain.CollectResult, logs []domain.LogEvent) error {
	for _, l := range logs {
		target, at := targetAt(r, l.Target, l.At)
		if _, err := tx.ExecContext(ctx, `INSERT INTO logs (target, at, level, template, message) VALUES (?, ?, ?, ?, ?)`,
			target, ms(at), l.Level, textutil.TruncateBytes(l.Template, maxLogMessageBytes), textutil.TruncateBytes(l.Message, maxLogMessageBytes)); err != nil {
			return fmt.Errorf("storage: insert log %s: %w", target, err)
		}
	}
	return nil
}

// publishSeries adds series created by a committed transaction to the cache.
func (s *SQLite) publishSeries(newSeries map[seriesKey]seriesEntry) {
	if len(newSeries) == 0 {
		return
	}
	s.mu.Lock()
	for k, v := range newSeries {
		s.series[k] = v
	}
	s.mu.Unlock()
}

// seriesID resolves (creating if needed) the series id. Rows upserted inside
// tx are recorded in pending and only published to the cache after commit.
//
// A cached series is returned without touching the database unless unit is
// non-empty and differs from the cached unit; then the row is upserted so a
// unit that first appears after the series was created is recorded at once.
// An empty unit never clears a stored one.
func (s *SQLite) seriesID(ctx context.Context, tx *sql.Tx, target, name string, labels map[string]string, unit string, pending map[seriesKey]seriesEntry) (int64, error) {
	lj, err := canonicalLabels(labels)
	if err != nil {
		return 0, err
	}
	k := seriesKey{target: target, name: name, labels: lj}
	e, ok := pending[k]
	if !ok {
		s.mu.Lock()
		e, ok = s.series[k]
		s.mu.Unlock()
	}
	if ok && (unit == "" || unit == e.unit) {
		return e.id, nil
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO series (target, name, labels, unit) VALUES (?, ?, ?, ?)
		ON CONFLICT (target, name, labels) DO UPDATE SET unit = CASE WHEN excluded.unit <> '' THEN excluded.unit ELSE series.unit END
		RETURNING id, unit`, target, name, lj, unit).Scan(&e.id, &e.unit)
	if err != nil {
		return 0, fmt.Errorf("upsert series %s/%s: %w", target, name, err)
	}
	pending[k] = e
	return e.id, nil
}

// LatestMetrics returns the latest raw sample of every series of target.
func (s *SQLite) LatestMetrics(ctx context.Context, target string) ([]domain.Metric, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	rows, err := s.r.QueryContext(ctx, `
		SELECT s.name, s.labels, s.unit, r.ts, r.value
		FROM series s
		JOIN metrics_raw r ON r.series_id = s.id
		WHERE s.target = ?
		  AND r.ts = (SELECT MAX(ts) FROM metrics_raw WHERE series_id = s.id)
		GROUP BY s.id
		ORDER BY s.name, s.labels`, target)
	if err != nil {
		return nil, fmt.Errorf("storage: latest metrics %s: %w", target, err)
	}
	defer rows.Close()
	var out []domain.Metric
	for rows.Next() {
		var (
			m      domain.Metric
			labels string
			ts     int64
		)
		if err := rows.Scan(&m.Name, &labels, &m.Unit, &ts, &m.Value); err != nil {
			return nil, fmt.Errorf("storage: latest metrics %s: scan: %w", target, err)
		}
		if m.Labels, err = parseLabels(labels); err != nil {
			return nil, fmt.Errorf("storage: latest metrics %s: %w", target, err)
		}
		m.Target = target
		m.At = fromMS(ts)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: latest metrics %s: %w", target, err)
	}
	return out, nil
}

// MetricSeries returns points of target/metric in [from, to] (inclusive; for
// rollups the bucket start time is compared). When the metric has several
// label sets (e.g. disk paths), points sharing a timestamp are merged:
// count-weighted average, min of mins, max of maxes, summed counts. Raw points
// have Min = Max = Value and Count = 1.
func (s *SQLite) MetricSeries(ctx context.Context, target, metric string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error) {
	return s.metricSeries(ctx, target, metric, nil, g, from, to)
}

// MetricSeriesFor is MetricSeries restricted to the single series whose labels
// equal labels exactly (nil and empty both mean the unlabelled series); label
// sets are never merged. An unknown series yields an empty slice and nil error.
func (s *SQLite) MetricSeriesFor(ctx context.Context, target, metric string, labels map[string]string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error) {
	lj, err := canonicalLabels(labels)
	if err != nil {
		return nil, fmt.Errorf("storage: metric series %s/%s: %w", target, metric, err)
	}
	return s.metricSeries(ctx, target, metric, &lj, g, from, to)
}

// metricSeries implements MetricSeries and, when labels is non-nil,
// MetricSeriesFor (exact canonical label JSON match).
func (s *SQLite) metricSeries(ctx context.Context, target, metric string, labels *string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	filter := ""
	args := []any{target, metric}
	if labels != nil {
		filter = ` AND s.labels = ?`
		args = append(args, *labels)
	}
	args = append(args, ms(from), ms(to))
	var q string
	switch g {
	case domain.GranRaw, "":
		q = `SELECT r.ts, SUM(r.value) / COUNT(*), MIN(r.value), MAX(r.value), COUNT(*)
			FROM metrics_raw r JOIN series s ON s.id = r.series_id
			WHERE s.target = ? AND s.name = ?` + filter + ` AND r.ts BETWEEN ? AND ?
			GROUP BY r.ts ORDER BY r.ts`
	case domain.Gran5m, domain.Gran1h:
		table := "metrics_5m"
		if g == domain.Gran1h {
			table = "metrics_1h"
		}
		q = `SELECT b.bucket, SUM(b.avg * b.count) / SUM(b.count), MIN(b.min), MAX(b.max), SUM(b.count)
			FROM ` + table + ` b JOIN series s ON s.id = b.series_id
			WHERE s.target = ? AND s.name = ?` + filter + ` AND b.bucket BETWEEN ? AND ?
			GROUP BY b.bucket ORDER BY b.bucket`
	default:
		return nil, fmt.Errorf("storage: metric series: unknown granularity %q", g)
	}
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: metric series %s/%s: %w", target, metric, err)
	}
	defer rows.Close()
	out := []domain.MetricPoint{}
	for rows.Next() {
		var (
			p  domain.MetricPoint
			ts int64
		)
		if err := rows.Scan(&ts, &p.Value, &p.Min, &p.Max, &p.Count); err != nil {
			return nil, fmt.Errorf("storage: metric series %s/%s: scan: %w", target, metric, err)
		}
		p.At = fromMS(ts)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: metric series %s/%s: %w", target, metric, err)
	}
	return out, nil
}

// SeriesLabels returns the distinct label sets stored for target/metric,
// ordered by their canonical JSON. An unlabelled series yields an empty,
// non-nil map. Unknown metrics yield an empty slice.
func (s *SQLite) SeriesLabels(ctx context.Context, target, metric string) ([]map[string]string, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	rows, err := s.r.QueryContext(ctx, `SELECT labels FROM series WHERE target = ? AND name = ? ORDER BY labels`, target, metric)
	if err != nil {
		return nil, fmt.Errorf("storage: series labels %s/%s: %w", target, metric, err)
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var lj string
		if err := rows.Scan(&lj); err != nil {
			return nil, fmt.Errorf("storage: series labels %s/%s: scan: %w", target, metric, err)
		}
		l, err := parseLabels(lj)
		if err != nil {
			return nil, fmt.Errorf("storage: series labels %s/%s: %w", target, metric, err)
		}
		if l == nil {
			l = map[string]string{}
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: series labels %s/%s: %w", target, metric, err)
	}
	return out, nil
}

// RecentLogs returns up to limit log events of target (all targets when
// target is "") at or after since, newest first. limit <= 0 means 100.
func (s *SQLite) RecentLogs(ctx context.Context, target string, since time.Time, limit int) ([]domain.LogEvent, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	if limit <= 0 {
		limit = defaultRecentLogsLimit
	}
	q := `SELECT target, at, level, template, message FROM logs WHERE at >= ?`
	args := []any{ms(since)}
	if target != "" {
		q += ` AND target = ?`
		args = append(args, target)
	}
	q += ` ORDER BY at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: recent logs %s: %w", target, err)
	}
	defer rows.Close()
	var out []domain.LogEvent
	for rows.Next() {
		var (
			l  domain.LogEvent
			at int64
		)
		if err := rows.Scan(&l.Target, &at, &l.Level, &l.Template, &l.Message); err != nil {
			return nil, fmt.Errorf("storage: recent logs %s: scan: %w", target, err)
		}
		l.At = fromMS(at)
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: recent logs %s: %w", target, err)
	}
	return out, nil
}

// ChangesBetween returns change events of targets (all when empty) with
// from <= At <= to, oldest first.
func (s *SQLite) ChangesBetween(ctx context.Context, targets []string, from, to time.Time) ([]domain.ChangeEvent, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	q := `SELECT target, kind, at, detail FROM changes WHERE at BETWEEN ? AND ?`
	args := []any{ms(from), ms(to)}
	if len(targets) > 0 {
		q += ` AND target IN (` + placeholders(len(targets)) + `)` //nolint:gosec // G202: only "?" placeholders are concatenated; values are bound args
		for _, t := range targets {
			args = append(args, t)
		}
	}
	q += ` ORDER BY at, id`
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: changes between: %w", err)
	}
	defer rows.Close()
	var out []domain.ChangeEvent
	for rows.Next() {
		var (
			c      domain.ChangeEvent
			kind   string
			at     int64
			detail string
		)
		if err := rows.Scan(&c.Target, &kind, &at, &detail); err != nil {
			return nil, fmt.Errorf("storage: changes between: scan: %w", err)
		}
		c.Kind = domain.ChangeKind(kind)
		c.At = fromMS(at)
		if detail != "" && detail != "{}" {
			if err := json.Unmarshal([]byte(detail), &c.Detail); err != nil {
				return nil, fmt.Errorf("storage: changes between: detail: %w", err)
			}
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: changes between: %w", err)
	}
	return out, nil
}

// Baseline compares the series target/metric/labels (exact canonical label
// match; nil and empty both mean the unlabelled series) at time at with its
// usual values. Values of other label sets are never consulted.
//
//   - Current: the series' latest raw value at or before at (else its latest
//     5m avg at or before at).
//   - LastWeek: average over exactly [at-7d-15m, at-7d+15m). Every 5m bucket
//     overlapping that window takes part, weighted by its sample count times
//     the fraction of the bucket inside the window, so an unaligned at is
//     neither skewed forward nor backward. nil if no bucket overlaps.
//   - Rolling24h: average over [at-24h, at) from 1h buckets, weighted the same
//     way (the partial first hour counts proportionally; the current hour
//     counts once it is rolled up). nil if no bucket overlaps.
//
// Labels is set on the result. Returns domain.ErrNotFound (wrapped) if the
// series does not exist or has no data at or before at.
func (s *SQLite) Baseline(ctx context.Context, target, metric string, labels map[string]string, at time.Time) (domain.Baseline, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	b := domain.Baseline{Target: target, Metric: metric}
	if len(labels) > 0 {
		b.Labels = make(map[string]string, len(labels))
		for k, v := range labels {
			b.Labels[k] = v
		}
	}
	lj, err := canonicalLabels(labels)
	if err != nil {
		return b, fmt.Errorf("storage: baseline %s/%s: %w", target, metric, err)
	}

	var seriesID int64
	err = s.r.QueryRowContext(ctx, `SELECT id, unit FROM series WHERE target = ? AND name = ? AND labels = ?`,
		target, metric, lj).Scan(&seriesID, &b.Unit)
	if errors.Is(err, sql.ErrNoRows) {
		return b, fmt.Errorf("storage: baseline %s/%s%s: %w", target, metric, lj, domain.ErrNotFound)
	}
	if err != nil {
		return b, fmt.Errorf("storage: baseline %s/%s: series: %w", target, metric, err)
	}

	err = s.r.QueryRowContext(ctx, `SELECT value FROM metrics_raw WHERE series_id = ? AND ts <= ?
		ORDER BY ts DESC LIMIT 1`, seriesID, ms(at)).Scan(&b.Current)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.r.QueryRowContext(ctx, `SELECT avg FROM metrics_5m WHERE series_id = ? AND bucket <= ?
			ORDER BY bucket DESC LIMIT 1`, seriesID, ms(at)).Scan(&b.Current)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return b, fmt.Errorf("storage: baseline %s/%s%s: %w", target, metric, lj, domain.ErrNotFound)
	}
	if err != nil {
		return b, fmt.Errorf("storage: baseline %s/%s: current: %w", target, metric, err)
	}

	lw := at.Add(-7 * 24 * time.Hour)
	if b.LastWeek, err = s.windowAvg(ctx, "metrics_5m", bucket5m, seriesID,
		ms(lw.Add(-baselineHalfWindow)), ms(lw.Add(baselineHalfWindow))); err != nil {
		return b, fmt.Errorf("storage: baseline %s/%s: last week: %w", target, metric, err)
	}
	if b.Rolling24h, err = s.windowAvg(ctx, "metrics_1h", bucket1h, seriesID,
		ms(at.Add(-24*time.Hour)), ms(at)); err != nil {
		return b, fmt.Errorf("storage: baseline %s/%s: rolling 24h: %w", target, metric, err)
	}
	return b, nil
}

// baselineHalfWindow is the half width of the Baseline last-week window.
const baselineHalfWindow = 15 * time.Minute

// windowAvg returns the average of series over [from, to) (unix ms) from the
// rollup table whose buckets are step ms wide. Each overlapping bucket is
// weighted by count * overlap, where overlap is the part of the bucket that
// lies inside the window. nil when no bucket overlaps.
func (s *SQLite) windowAvg(ctx context.Context, table string, step, seriesID, from, to int64) (*float64, error) {
	var v sql.NullFloat64
	err := s.r.QueryRowContext(ctx, `
		SELECT SUM(avg * count * (MIN(bucket + ?1, ?3) - MAX(bucket, ?2))) /
		       SUM(count * (MIN(bucket + ?1, ?3) - MAX(bucket, ?2)))
		FROM `+table+`
		WHERE series_id = ?4 AND bucket > ?2 - ?1 AND bucket < ?3`,
		step, from, to, seriesID).Scan(&v)
	if err != nil {
		return nil, err
	}
	if !v.Valid {
		return nil, nil
	}
	f := v.Float64
	return &f, nil
}
