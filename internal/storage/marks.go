package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// LastNotified returns when a notification with key was last sent (as
// recorded by SetLastNotified), or the zero time if never or if the mark was
// pruned by retention.
func (s *SQLite) LastNotified(ctx context.Context, key string) (time.Time, error) {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var at int64
	err := s.r.QueryRowContext(ctx, `SELECT at FROM notify_marks WHERE key = ?`, key).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("storage: last notified %q: %w", key, err)
	}
	return fromMS(at), nil
}

// SetLastNotified records (upserts) that a notification with key was sent at
// at. Marks older than Retention.Changes are deleted by ApplyRetention.
func (s *SQLite) SetLastNotified(ctx context.Context, key string, at time.Time) error {
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	if _, err := s.w.ExecContext(ctx, `INSERT INTO notify_marks (key, at) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET at = excluded.at`, key, ms(at)); err != nil {
		return fmt.Errorf("storage: set last notified %q: %w", key, err)
	}
	return nil
}
