// Package mysql collects MySQL / MariaDB status for TerseWatch.
//
// Supported servers (same statement in deploy/mysql-readonly.sql and README):
//   - MySQL 8.x: status/variables, PROCESSLIST, INNODB_TRX; lock waits from
//     performance_schema.data_lock_waits, or INNODB_TRX (no blocker) when
//     performance_schema=OFF. Execution limit: MAX_EXECUTION_TIME hint.
//   - MySQL 5.7.8+: same, lock waits from information_schema.INNODB_LOCK_WAITS
//     (MAX_EXECUTION_TIME needs 5.7.8).
//   - MariaDB 10.x/11.x: same, lock waits from INNODB_LOCK_WAITS; execution
//     limit SET STATEMENT max_statement_time ... FOR.
//
// Safety (CLAUDE.md hard rules):
//   - Only SELECT / SHOW statements are ever sent; every statement passes
//     checkReadOnly before it reaches the driver. The account is expected to be
//     read-only as well (PROCESS + SELECT on performance_schema is enough).
//   - The connection pool is capped at 1..2 (SetMaxOpenConns/SetMaxIdleConns).
//   - Only cheap status queries with LIMIT are used: SHOW GLOBAL STATUS /
//     VARIABLES filtered by name, PROCESSLIST and InnoDB transaction views.
//     No table data is read and no schema is scanned.
//   - SELECTs carry a server-side execution limit (MySQL optimizer hint
//     MAX_EXECUTION_TIME, MariaDB SET STATEMENT max_statement_time ... FOR) in
//     addition to the ctx deadline.
//   - The DSN comes from an environment variable and is never logged or put
//     into an error message.
package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"

	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// Option customises New.
type Option func(*options)

type options struct{ log *slog.Logger }

// WithLogger sets the logger (default: discard).
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.log = l
		}
	}
}

func loggerOf(opts []Option) *slog.Logger {
	o := options{log: slog.New(slog.DiscardHandler)}
	for _, fn := range opts {
		fn(&o)
	}
	return o.log
}

// New builds the collectors and Snapshotter for one mysql target. The DSN is
// read from the environment variable named by t.MySQL.DSNEnv via getenv.
// No connection is opened until the first Collect.
func New(t config.Target, iv config.Intervals, getenv func(string) string, opts ...Option) (domain.TargetSet, error) {
	if t.MySQL == nil || t.MySQL.DSNEnv == "" {
		return domain.TargetSet{}, fmt.Errorf("mysql target %q: mysql.dsn_env is required", t.Name)
	}
	if getenv == nil {
		return domain.TargetSet{}, fmt.Errorf("mysql target %q: getenv is nil", t.Name)
	}
	dsn := getenv(t.MySQL.DSNEnv)
	if dsn == "" {
		return domain.TargetSet{}, fmt.Errorf("mysql target %q: environment variable %s is empty", t.Name, t.MySQL.DSNEnv)
	}
	log := loggerOf(opts)
	cfg, err := mysqldrv.ParseDSN(dsn)
	if err != nil {
		// The driver error may echo parts of the DSN: do not wrap it.
		return domain.TargetSet{}, fmt.Errorf("mysql target %q: invalid DSN in environment variable %s", t.Name, t.MySQL.DSNEnv)
	}
	timeout := collector.Timeout(iv)
	cfg.Timeout = timeout
	cfg.ReadTimeout = timeout + time.Second
	cfg.WriteTimeout = timeout + time.Second
	cfg.MultiStatements = false
	cfg.AllowAllFiles = false
	cfg.Logger = driverLogger{log: log}
	conn, err := mysqldrv.NewConnector(cfg)
	if err != nil {
		return domain.TargetSet{}, fmt.Errorf("mysql target %q: invalid DSN configuration in %s", t.Name, t.MySQL.DSNEnv)
	}
	main, live := openPools(conn, collector.ClampConns(t.MySQL.MaxConns))
	return newTargetSet(t.Name, main, live, iv, log, time.Now), nil
}

// openPools splits the connection budget (1..2, never exceeded in total).
// With 2 connections liveness gets its own 1-connection pool so a busy
// metrics/heavy/snapshot query can never make PingContext wait for the pool
// (which would produce a false "down" during a real incident). With 1
// connection everything shares one pool and liveness applies the pool-busy
// rule (see livenessCollector).
func openPools(conn driver.Connector, n int) (main, live *dbSource) {
	open := func(size int) *dbSource {
		db := sql.OpenDB(conn)
		db.SetMaxOpenConns(size)
		db.SetMaxIdleConns(size)
		db.SetConnMaxLifetime(10 * time.Minute)
		db.SetConnMaxIdleTime(5 * time.Minute)
		return &dbSource{db: db}
	}
	if n >= 2 {
		return open(1), open(1)
	}
	m := open(1)
	return m, m
}

// newTargetSet wires collectors around a main source and a liveness source
// (the same value when the connection budget is 1); now is the clock (tests
// pass a fake).
func newTargetSet(name string, src, live source, iv config.Intervals, log *slog.Logger, now func() time.Time) domain.TargetSet {
	closeFn := src.Close
	if live != src {
		closeFn = func() error { return errors.Join(src.Close(), live.Close()) }
	}
	inst := &instance{
		name:        name,
		src:         src,
		live:        live,
		log:         log.With("collector", "mysql", "target", name),
		now:         now,
		stmtTimeout: collector.Timeout(iv),
	}
	return domain.TargetSet{
		Target: name,
		Collectors: []domain.ScheduledCollector{
			collector.Entry(&livenessCollector{inst: inst}, name, domain.TierLiveness, iv),
			collector.Entry(&metricsCollector{inst: inst}, name, domain.TierMetrics, iv),
			collector.Entry(&heavyCollector{inst: inst}, name, domain.TierHeavy, iv),
		},
		Snapshotter: &snapshotter{inst: inst, timeout: collector.Timeout(iv)},
		Close:       closeFn,
	}
}

// driverLogger routes go-sql-driver messages to slog without a global logger.
type driverLogger struct{ log *slog.Logger }

func (l driverLogger) Print(v ...any) { l.log.Warn("mysql driver", "msg", fmt.Sprint(v...)) }

// ---------------------------------------------------------------------------
// source: the only path to the database.
// ---------------------------------------------------------------------------

// source is the narrow database surface used by the collectors. Tests replace
// it with an in-package fake.
type source interface {
	Ping(ctx context.Context) error
	// Query runs a read-only statement and returns at most maxRows rows with
	// every column as a string (NULL => "").
	Query(ctx context.Context, q string, maxRows int) ([][]string, error)
	// PoolStats reports connection pool occupancy.
	PoolStats() poolStats
	Close() error
}

// poolStats is the subset of sql.DBStats the liveness pool-busy rule uses.
type poolStats struct {
	InUse     int
	MaxOpen   int
	WaitCount int64
}

func (p poolStats) pool() collector.PoolStats {
	return collector.PoolStats{InUse: p.InUse, Size: p.MaxOpen, Waits: uint64(max(p.WaitCount, 0))}
}

type dbSource struct{ db *sql.DB }

func (s *dbSource) Ping(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	return nil
}

func (s *dbSource) Close() error { return s.db.Close() }

func (s *dbSource) PoolStats() poolStats {
	st := s.db.Stats()
	return poolStats{InUse: st.InUse, MaxOpen: st.MaxOpenConnections, WaitCount: st.WaitCount}
}

func (s *dbSource) Query(ctx context.Context, q string, maxRows int) ([][]string, error) {
	if err := checkReadOnly(q); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("columns: %w", err)
	}
	var out [][]string
	for rows.Next() {
		if len(out) >= maxRows {
			break
		}
		raw := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		rec := make([]string, len(cols))
		for i, v := range raw {
			rec[i] = v.String
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

// ErrNotReadOnly is returned when a statement other than SELECT/SHOW would be sent.
var ErrNotReadOnly = errors.New("mysql: refused non read-only statement")

// checkReadOnly is a defence-in-depth guard: only single SELECT/SHOW
// statements (optionally wrapped in MariaDB SET STATEMENT ... FOR) pass.
func checkReadOnly(q string) error {
	s := strings.ToUpper(strings.TrimSpace(q))
	if strings.Contains(s, ";") {
		return ErrNotReadOnly
	}
	if strings.HasPrefix(s, "SET STATEMENT MAX_STATEMENT_TIME=") {
		i := strings.Index(s, " FOR ")
		if i < 0 {
			return ErrNotReadOnly
		}
		s = strings.TrimSpace(s[i+len(" FOR "):])
	}
	if strings.HasPrefix(s, "SELECT ") || strings.HasPrefix(s, "SHOW ") {
		for _, bad := range []string{" INTO ", " FOR UPDATE", " LOCK IN SHARE MODE", "SLEEP(", "BENCHMARK(", "GET_LOCK("} {
			if strings.Contains(s, bad) {
				return ErrNotReadOnly
			}
		}
		return nil
	}
	return ErrNotReadOnly
}

// ---------------------------------------------------------------------------
// instance: state shared by the tier collectors of one target.
// ---------------------------------------------------------------------------

type flavor int

const (
	flavorUnknown flavor = iota
	flavorMySQL
	flavorMariaDB
)

func (f flavor) String() string {
	switch f {
	case flavorMySQL:
		return "mysql"
	case flavorMariaDB:
		return "mariadb"
	}
	return "unknown"
}

type instance struct {
	name        string
	src         source // metrics, heavy, snapshot
	live        source // liveness ping; == src when max_conns is 1
	log         *slog.Logger
	now         func() time.Time
	stmtTimeout time.Duration

	mu     sync.Mutex
	flavor flavor
	vars   map[string]float64 // cached SHOW GLOBAL VARIABLES subset; nil until read
}

// getFlavor detects MySQL vs MariaDB once (SELECT VERSION()).
func (in *instance) getFlavor(ctx context.Context) flavor {
	in.mu.Lock()
	f := in.flavor
	in.mu.Unlock()
	if f != flavorUnknown {
		return f
	}
	rows, err := in.src.Query(ctx, "SELECT VERSION()", 1)
	if err != nil || len(rows) == 0 || len(rows[0]) == 0 {
		return flavorUnknown
	}
	f = flavorFromVersion(rows[0][0])
	in.mu.Lock()
	in.flavor = f
	in.mu.Unlock()
	return f
}

func flavorFromVersion(v string) flavor {
	if strings.Contains(strings.ToLower(v), "mariadb") {
		return flavorMariaDB
	}
	return flavorMySQL
}

// withExecLimit adds a server-side execution limit to a SELECT.
func withExecLimit(f flavor, q string, d time.Duration) string {
	q = strings.TrimSpace(q)
	if !strings.HasPrefix(strings.ToUpper(q), "SELECT ") {
		return q
	}
	switch f {
	case flavorMySQL:
		ms := d.Milliseconds()
		if ms < 1 {
			ms = 1
		}
		return fmt.Sprintf("SELECT /*+ MAX_EXECUTION_TIME(%d) */ %s", ms, q[len("SELECT "):])
	case flavorMariaDB:
		sec := d.Seconds()
		if sec <= 0 {
			sec = 1
		}
		return fmt.Sprintf("SET STATEMENT max_statement_time=%g FOR %s", sec, q)
	}
	return q
}

// errFlavorUnknown means the MySQL/MariaDB probe failed: without it no
// server-side execution limit can be attached, so information_schema /
// performance_schema SELECTs are skipped this tick (detection is retried on
// the next call).
var errFlavorUnknown = errors.New("server flavor unknown (VERSION() probe failed): skipped to avoid a SELECT without execution limit")

// selectRows runs a SELECT with the flavor-specific execution limit.
func (in *instance) selectRows(ctx context.Context, q string, maxRows int) ([][]string, error) {
	f := in.getFlavor(ctx)
	if f == flavorUnknown {
		return nil, errFlavorUnknown
	}
	return in.src.Query(ctx, withExecLimit(f, q, in.stmtTimeout), maxRows)
}
