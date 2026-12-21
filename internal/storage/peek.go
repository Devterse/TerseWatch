package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
)

// SchemaStatus is what a read-only look at a database file found.
type SchemaStatus struct {
	Exists  bool // the file exists (false: Open would create it)
	Current int  // highest applied migration (0: none)
	Latest  int  // highest migration this binary embeds
}

// NeedsMigration reports whether Open would apply migrations.
func (s SchemaStatus) NeedsMigration() bool { return s.Current < s.Latest }

// PeekSchema reports the schema version of the database at path without
// creating, migrating or writing it (for `tersewatch check`). It opens the
// file read-only and, if SQLite cannot do that (a WAL database whose -shm
// file it may not create), as immutable.
func PeekSchema(ctx context.Context, path string) (SchemaStatus, error) {
	ms, err := loadMigrations()
	if err != nil {
		return SchemaStatus{}, err
	}
	st := SchemaStatus{}
	if len(ms) > 0 {
		st.Latest = ms[len(ms)-1].version
	}
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("storage: stat %s: %w", path, err)
	}
	if fi.IsDir() {
		return st, fmt.Errorf("storage: %s is a directory", path)
	}
	st.Exists = true
	ctx, cancel := withTimeout(ctx, defaultOpTimeout)
	defer cancel()
	cur, err := peekVersion(ctx, "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		var ierr error
		if cur, ierr = peekVersion(ctx, "file:"+path+"?mode=ro&immutable=1"); ierr != nil {
			return st, fmt.Errorf("storage: read schema version of %s: %w", path, errors.Join(err, ierr))
		}
	}
	st.Current = cur
	return st, nil
}

func peekVersion(ctx context.Context, dsn string) (int, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, fmt.Errorf("open: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("query: %w", err)
	}
	if n == 0 {
		return 0, nil
	}
	var v int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, fmt.Errorf("query: %w", err)
	}
	return v, nil
}
