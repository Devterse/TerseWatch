// Package redis collects Redis status for TerseWatch.
//
// Safety (CLAUDE.md hard rules):
//   - Every command passes a read-only allowlist (checkAllowed) twice: in
//     guardedClient before the call and in a go-redis hook that also covers
//     pipelines and the connection handshake. Anything else (FLUSHALL, DEL,
//     CONFIG SET, KEYS, ...) is refused before touching the network.
//   - Pool size and max active connections are 1..2; the dedicated pipeline
//     pool is disabled so pipelines share the same capped pool; no retries.
//   - Key sampling uses SCAN with a bounded COUNT and a bounded number of
//     calls per run (never a full keyspace walk); the cursor is carried over
//     between runs so successive runs sample different parts of the keyspace.
//   - The username (optional) and password come from environment variables
//     and are never logged.
package redis

import (
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"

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

// New builds the collectors and Snapshotter for one redis target. The
// ACL username (optional) is read from the env var named t.Redis.UsernameEnv
// and the password (optional) from the one named t.Redis.PasswordEnv.
// No connection is opened until the first Collect.
func New(t config.Target, iv config.Intervals, getenv func(string) string, opts ...Option) (domain.TargetSet, error) {
	if t.Redis == nil || t.Redis.Addr == "" {
		return domain.TargetSet{}, fmt.Errorf("redis target %q: redis.addr is required", t.Name)
	}
	if getenv == nil {
		return domain.TargetSet{}, fmt.Errorf("redis target %q: getenv is nil", t.Name)
	}
	username := ""
	if t.Redis.UsernameEnv != "" {
		username = getenv(t.Redis.UsernameEnv)
		if username == "" {
			return domain.TargetSet{}, fmt.Errorf("redis target %q: environment variable %s is empty", t.Name, t.Redis.UsernameEnv)
		}
	}
	password := ""
	if t.Redis.PasswordEnv != "" {
		password = getenv(t.Redis.PasswordEnv)
		if password == "" {
			return domain.TargetSet{}, fmt.Errorf("redis target %q: environment variable %s is empty", t.Name, t.Redis.PasswordEnv)
		}
	}
	main, live := openClients(t.Redis, username, password, collector.Timeout(iv))
	return newTargetSet(t.Name, main, live, t.Redis.ScanSample, iv, loggerOf(opts), time.Now), nil
}

// openClients splits the connection budget (1..2, never exceeded in total).
// With 2 connections liveness gets its own 1-connection client so a busy
// INFO/SCAN/snapshot call can never make PING wait for the pool (a false
// "down" during a real incident). With 1 connection everything shares one
// client and liveness applies the pool-busy rule (see livenessCollector).
func openClients(r *config.RedisTarget, username, password string, timeout time.Duration) (main, live commander) {
	open := func() *guardedClient {
		c := goredis.NewClient(clientOptions(r, username, password, timeout, 1))
		c.AddHook(allowlistHook{})
		return &guardedClient{c: c}
	}
	if collector.ClampConns(r.MaxConns) >= 2 {
		return open(), open()
	}
	m := open()
	return m, m
}

// clientOptions builds conservative go-redis options (pool of n, clamped to
// 1..2, no retries, no pipeline pool, no CLIENT SETINFO / maint
// notifications handshake).
func clientOptions(r *config.RedisTarget, username, password string, timeout time.Duration, n int) *goredis.Options {
	n = collector.ClampConns(n)
	return &goredis.Options{
		Addr:                     r.Addr,
		Username:                 username,
		Password:                 password,
		DB:                       r.DB,
		Protocol:                 2,
		DisableIdentity:          true,
		MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
		PoolSize:                 n,
		MaxActiveConns:           n,
		MaxIdleConns:             n,
		MinIdleConns:             0,
		PipelinePoolSize:         -1,
		MaxRetries:               -1,
		DialerRetries:            1,
		DialTimeout:              timeout,
		ReadTimeout:              timeout,
		WriteTimeout:             timeout,
		PoolTimeout:              timeout,
		ContextTimeoutEnabled:    true,
		ReadBufferSize:           16 * 1024,
		WriteBufferSize:          4 * 1024,
		ConnMaxLifetime:          10 * time.Minute,
		ConnMaxIdleTime:          5 * time.Minute,
	}
}

// newTargetSet wires collectors around cmd and the liveness client live (the
// same value when the connection budget is 1); now is the clock (tests pass
// a fake).
func newTargetSet(name string, cmd, live commander, scanSample int, iv config.Intervals, log *slog.Logger, now func() time.Time) domain.TargetSet {
	closeFn := cmd.Close
	if live != cmd {
		closeFn = func() error { return errors.Join(cmd.Close(), live.Close()) }
	}
	inst := &instance{name: name, cmd: cmd, live: live, log: log.With("collector", "redis", "target", name), now: now}
	return domain.TargetSet{
		Target: name,
		Collectors: []domain.ScheduledCollector{
			collector.Entry(&livenessCollector{inst: inst}, name, domain.TierLiveness, iv),
			collector.Entry(&metricsCollector{inst: inst}, name, domain.TierMetrics, iv),
			collector.Entry(&heavyCollector{inst: inst, sample: clampSample(scanSample)}, name, domain.TierHeavy, iv),
		},
		Snapshotter: &snapshotter{inst: inst, timeout: collector.Timeout(iv)},
		Close:       closeFn,
	}
}

type instance struct {
	name string
	cmd  commander // metrics, heavy, snapshot
	live commander // liveness PING; == cmd when max_conns is 1
	log  *slog.Logger
	now  func() time.Time

	// restarts counts process restarts seen by the metrics tier, so the
	// heavy tier can reset its SLOWLOG id watermark.
	restarts atomic.Int64
}

func clampSample(n int) int {
	if n < 1 {
		return 100
	}
	if n > 1000 {
		return 1000
	}
	return n
}
