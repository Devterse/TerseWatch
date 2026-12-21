package redis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"github.com/Devterse/TerseWatch/internal/collector"
)

// ErrCommandNotAllowed is returned (without touching the network) for any
// command outside the read-only allowlist.
var ErrCommandNotAllowed = errors.New("redis: command not in read-only allowlist")

// Bounds enforced by the allowlist.
const (
	maxScanCount  = 1000 // SCAN ... COUNT n
	maxSlowlogGet = 128  // SLOWLOG GET n
)

// checkAllowed enforces the read-only command allowlist (CLAUDE.md hard rule).
//
// Allowed (exactly the commands the collector sends; deploy/redis-acl.txt
// grants the same set server-side):
//   - PING, INFO [section...], PTTL key
//   - SLOWLOG GET [n<=128], SLOWLOG LEN (never RESET)
//   - SCAN cursor ... COUNT n (COUNT is mandatory, n<=1000; MATCH/TYPE allowed)
//   - HELLO, AUTH, SELECT: connection handshake issued by go-redis itself
//
// DBSIZE, TTL, TYPE, MEMORY USAGE and CONFIG GET are not sent and therefore
// not allowed (least privilege); maxmemory and key counts come from INFO.
//
// CLIENT LIST is deliberately NOT allowed: it is O(number of clients), its
// output carries client addresses and last commands, and INFO clients already
// gives connected/blocked counts.
func checkAllowed(args []any) error {
	if len(args) == 0 {
		return ErrCommandNotAllowed
	}
	name := strings.ToUpper(fmt.Sprint(args[0]))
	refuse := func() error { return fmt.Errorf("%w: %s", ErrCommandNotAllowed, name) }
	argStr := func(i int) string {
		if i < len(args) {
			return strings.ToUpper(fmt.Sprint(args[i]))
		}
		return ""
	}
	switch name {
	case "PING", "INFO", "HELLO", "AUTH", "SELECT":
		return nil
	case "PTTL":
		if len(args) != 2 {
			return refuse()
		}
		return nil
	case "SLOWLOG":
		switch argStr(1) {
		case "LEN":
			if len(args) == 2 {
				return nil
			}
		case "GET":
			if len(args) == 2 {
				return nil
			}
			if len(args) == 3 {
				if n, err := strconv.Atoi(argStr(2)); err == nil && n > 0 && n <= maxSlowlogGet {
					return nil
				}
			}
		}
		return fmt.Errorf("%w: SLOWLOG %s", ErrCommandNotAllowed, argStr(1))
	case "SCAN":
		if len(args) < 2 {
			return refuse()
		}
		hasCount := false
		for i := 2; i < len(args); i += 2 {
			opt := argStr(i)
			if i+1 >= len(args) {
				return refuse()
			}
			switch opt {
			case "COUNT":
				n, err := strconv.Atoi(argStr(i + 1))
				if err != nil || n < 1 || n > maxScanCount {
					return fmt.Errorf("%w: SCAN COUNT must be 1..%d", ErrCommandNotAllowed, maxScanCount)
				}
				hasCount = true
			case "MATCH", "TYPE":
			default:
				return refuse()
			}
		}
		if !hasCount {
			return fmt.Errorf("%w: SCAN requires COUNT", ErrCommandNotAllowed)
		}
		return nil
	}
	return refuse()
}

// allowlistHook enforces checkAllowed on every command and pipeline that the
// go-redis client issues, including its own handshake, so even code that
// bypasses guardedClient cannot send a write.
type allowlistHook struct{}

func (allowlistHook) DialHook(next goredis.DialHook) goredis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return next(ctx, network, addr)
	}
}

func (allowlistHook) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if err := checkAllowed(cmd.Args()); err != nil {
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}

func (allowlistHook) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []goredis.Cmder) error {
		for _, c := range cmds {
			if err := checkAllowed(c.Args()); err != nil {
				for _, c2 := range cmds {
					c2.SetErr(err)
				}
				return err
			}
		}
		return next(ctx, cmds)
	}
}

// commander is the only surface collectors use to talk to Redis. Every call
// is checked against the allowlist before reaching the client.
type commander interface {
	Do(ctx context.Context, args ...any) (any, error)
	// Batch pipelines cmds; results[i]/errs[i] correspond to cmds[i].
	Batch(ctx context.Context, cmds [][]any) ([]any, []error, error)
	// PoolStats reports connection pool occupancy.
	PoolStats() poolStats
	Close() error
}

// poolStats is the subset of go-redis pool stats the liveness pool-busy
// rule uses.
type poolStats struct {
	InUse    int
	PoolSize int
	Timeouts uint32 // pool wait timeouts so far
	Waits    uint32 // pool waits so far
}

func (p poolStats) pool() collector.PoolStats {
	return collector.PoolStats{InUse: p.InUse, Size: p.PoolSize, Waits: uint64(p.Waits), Timeouts: uint64(p.Timeouts)}
}

type guardedClient struct{ c *goredis.Client }

func (g *guardedClient) Do(ctx context.Context, args ...any) (any, error) {
	if err := checkAllowed(args); err != nil {
		return nil, err
	}
	v, err := g.c.Do(ctx, args...).Result()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", strings.ToUpper(fmt.Sprint(args[0])), err)
	}
	return v, nil
}

func (g *guardedClient) Batch(ctx context.Context, cmds [][]any) ([]any, []error, error) {
	for _, a := range cmds {
		if err := checkAllowed(a); err != nil {
			return nil, nil, err
		}
	}
	pipe := g.c.Pipeline()
	res := make([]*goredis.Cmd, len(cmds))
	for i, a := range cmds {
		res[i] = pipe.Do(ctx, a...)
	}
	if _, err := pipe.Exec(ctx); err != nil && !isRedisReplyErr(err) {
		return nil, nil, fmt.Errorf("pipeline: %w", err)
	}
	vals := make([]any, len(cmds))
	errs := make([]error, len(cmds))
	for i, c := range res {
		vals[i], errs[i] = c.Result()
	}
	return vals, errs, nil
}

func (g *guardedClient) Close() error { return g.c.Close() }

func (g *guardedClient) PoolStats() poolStats {
	st := g.c.PoolStats()
	return poolStats{
		InUse:    int(st.TotalConns) - int(st.IdleConns),
		PoolSize: g.c.Options().PoolSize,
		Timeouts: st.Timeouts,
		Waits:    st.WaitCount,
	}
}

// isRedisReplyErr reports a per-command error reply (e.g. WRONGTYPE) as
// opposed to a transport failure.
func isRedisReplyErr(err error) bool {
	var re goredis.Error
	return errors.As(err, &re) && !errors.Is(err, context.DeadlineExceeded)
}
