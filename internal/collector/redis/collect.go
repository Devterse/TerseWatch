package redis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/Devterse/TerseWatch/internal/collector"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// parseInfo parses INFO output into field => value. Keyspace lines
// ("db0:keys=1,expires=0,avg_ttl=0") are kept as-is under their db name.
func parseInfo(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		out[k] = v
	}
	return out
}

func infoFloat(m map[string]string, k string) (float64, bool) {
	v, ok := m[k]
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	return f, err == nil
}

// keyspaceTotals sums keys/expires over every dbN line.
func keyspaceTotals(m map[string]string) (keys, expires float64, ok bool) {
	for k, v := range m {
		if !strings.HasPrefix(k, "db") {
			continue
		}
		if _, err := strconv.Atoi(k[2:]); err != nil {
			continue
		}
		for _, kv := range strings.Split(v, ",") {
			name, val, _ := strings.Cut(kv, "=")
			f, err := strconv.ParseFloat(val, 64)
			if err != nil {
				continue
			}
			switch name {
			case "keys":
				keys += f
				ok = true
			case "expires":
				expires += f
			}
		}
	}
	return keys, expires, ok
}

func asString(v any) (string, error) {
	switch s := v.(type) {
	case string:
		return s, nil
	case []byte:
		return string(s), nil
	}
	return "", fmt.Errorf("unexpected reply type %T", v)
}

func asInt(v any) (int64, error) {
	switch n := v.(type) {
	case int64:
		return n, nil
	case string:
		return strconv.ParseInt(n, 10, 64)
	}
	return 0, fmt.Errorf("unexpected reply type %T", v)
}

func (in *instance) info(ctx context.Context) (map[string]string, error) {
	v, err := in.cmd.Do(ctx, "INFO")
	if err != nil {
		return nil, err
	}
	s, err := asString(v)
	if err != nil {
		return nil, fmt.Errorf("INFO: %w", err)
	}
	return parseInfo(s), nil
}

// ---------------------------------------------------------------------------
// liveness
// ---------------------------------------------------------------------------

type livenessCollector struct {
	inst *instance
	fail collector.FailureLog
}

func (c *livenessCollector) Name() string { return "redis:" + c.inst.name + ":liveness" }

// Collect sends PING. A failure is an observation (Up=false), not an error.
//
// Pool-busy rule (max_conns == 1 only, where liveness shares the single
// connection with metrics/heavy/snapshot): if PING fails with a pool timeout
// or ctx expiry while the pool was fully in use (or had to wait for it), the
// server is not reported down: the call holding the connection proves the
// server answered recently. We report Up=true plus
// redis.liveness_pool_busy=1. A dead server is still detected: the busy call
// fails, frees the connection, and the next PING fails normally.
func (c *livenessCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	in := c.inst
	at := in.now()
	res := domain.CollectResult{Target: in.name, Tier: domain.TierLiveness, At: at}
	shared := in.live == in.cmd
	before := in.live.PoolStats()
	_, err := in.live.Do(ctx, "PING")
	if err == nil {
		c.fail.OK(in.log, "redis liveness recovered")
		res.Up = collector.BoolPtr(true)
		if shared {
			res.Metrics = append(res.Metrics, domain.Metric{Target: in.name, Name: "redis.liveness_pool_busy", Value: 0, At: at})
		}
		return res, nil
	}
	after := in.live.PoolStats()
	if collector.PoolBusy(shared, err, ctx.Err(), before.pool(), after.pool(), goredis.ErrPoolTimeout) {
		in.log.Debug("liveness PING timed out waiting for the shared connection; not reporting down", "in_use", before.InUse, "pool_size", before.PoolSize)
		res.Up = collector.BoolPtr(true)
		res.Metrics = append(res.Metrics, domain.Metric{Target: in.name, Name: "redis.liveness_pool_busy", Value: 1, At: at})
		return res, nil
	}
	res.Up = collector.BoolPtr(false)
	c.fail.Fail(in.log, "redis liveness ping failed", err)
	return res, nil
}

// ---------------------------------------------------------------------------
// metrics (INFO)
// ---------------------------------------------------------------------------

type infoSample struct {
	at   time.Time
	info map[string]string
}

type metricsCollector struct {
	inst *instance
	prev *infoSample

	unlimitedWarned bool // maxmemory=0 warning logged (reset when maxmemory > 0)
}

// MaxmemoryUnlimitedWarning is logged once (and again only after maxmemory
// was set and reset to 0) when the server has no memory limit.
const MaxmemoryUnlimitedWarning = "redis maxmemory is 0 (unlimited): redis.memory_usage_percent is not reported; set maxmemory or alert on redis.used_memory"

func (c *metricsCollector) Name() string { return "redis:" + c.inst.name + ":metrics" }

func (c *metricsCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	at := c.inst.now()
	res := domain.CollectResult{Target: c.inst.name, Tier: domain.TierMetrics, At: at}
	info, err := c.inst.info(ctx)
	if err != nil {
		return res, fmt.Errorf("redis %s: %w", c.inst.name, err)
	}
	cur := &infoSample{at: at, info: info}
	res.Metrics, res.Changes = computeMetrics(c.inst.name, cur, c.prev)
	if mx, ok := infoFloat(info, "maxmemory"); ok {
		if mx == 0 && !c.unlimitedWarned {
			c.inst.log.Warn(MaxmemoryUnlimitedWarning)
		}
		c.unlimitedWarned = mx == 0
	}
	for _, ch := range res.Changes {
		if ch.Kind == domain.ChangeProcessRestart {
			c.inst.restarts.Add(1)
		}
	}
	c.prev = cur
	return res, nil
}

// computeMetrics derives gauges/rates from INFO and detects restarts
// (uptime_in_seconds decreased) and maxmemory / maxmemory_policy changes.
func computeMetrics(target string, cur, prev *infoSample) ([]domain.Metric, []domain.ChangeEvent) {
	at := cur.at
	m := cur.info
	var ms []domain.Metric
	add := func(name string, v float64, unit string, labels map[string]string) {
		ms = append(ms, domain.Metric{Target: target, Name: name, Value: v, Unit: unit, Labels: labels, At: at})
	}
	gauge := func(key, name, unit string) {
		if v, ok := infoFloat(m, key); ok {
			add(name, v, unit, nil)
		}
	}
	gauge("used_memory", "redis.used_memory", "bytes")
	gauge("mem_fragmentation_ratio", "redis.mem_fragmentation_ratio", "ratio")
	gauge("connected_clients", "redis.connected_clients", "count")
	gauge("blocked_clients", "redis.blocked_clients", "count")
	gauge("evicted_keys", "redis.evicted_keys", "count")
	gauge("expired_keys", "redis.expired_keys", "count")
	gauge("rejected_connections", "redis.rejected_connections", "count")
	gauge("instantaneous_ops_per_sec", "redis.ops_per_sec", "1/s")
	gauge("uptime_in_seconds", "redis.uptime", "s")
	// maxmemory_policy is NOT a label: labels must be stable identity only
	// (the rule engine keys series by labels). Policy changes are reported as
	// config_change events and the policy appears in the snapshot.
	// With maxmemory 0 (unlimited, the self-hosted default) there is no
	// limit to be a percentage of: memory_usage_percent is not emitted (the
	// metrics collector logs MaxmemoryUnlimitedWarning once).
	if mx, ok := infoFloat(m, "maxmemory"); ok {
		add("redis.maxmemory", mx, "bytes", nil)
		if used, ok := infoFloat(m, "used_memory"); ok && mx > 0 {
			add("redis.memory_usage_percent", used/mx*100, "%", nil)
		}
	}
	if keys, expires, ok := keyspaceTotals(m); ok {
		add("redis.keys", keys, "count", nil)
		add("redis.keys_with_expire", expires, "count", nil)
	}

	hits, okH := infoFloat(m, "keyspace_hits")
	misses, okM := infoFloat(m, "keyspace_misses")

	if prev == nil {
		if okH && okM && hits+misses > 0 {
			add("redis.keyspace_hit_ratio", hits/(hits+misses), "ratio", nil)
		}
		return ms, nil
	}

	var changes []domain.ChangeEvent
	restarted := false
	if u, ok := infoFloat(m, "uptime_in_seconds"); ok {
		if pu, ok := infoFloat(prev.info, "uptime_in_seconds"); ok && u < pu {
			restarted = true
			changes = append(changes, domain.ChangeEvent{Target: target, Kind: domain.ChangeProcessRestart, At: at,
				Detail: map[string]string{
					"source":        "redis uptime_in_seconds",
					"prev_uptime_s": strconv.FormatFloat(pu, 'f', 0, 64),
					"uptime_s":      strconv.FormatFloat(u, 'f', 0, 64),
				}})
		}
	}
	for _, key := range []string{"maxmemory_policy", "maxmemory"} {
		old, okOld := prev.info[key]
		nw, okNew := m[key]
		if okOld && okNew && strings.TrimSpace(old) != strings.TrimSpace(nw) {
			changes = append(changes, domain.ChangeEvent{Target: target, Kind: domain.ChangeConfigChange, At: at,
				Detail: map[string]string{"source": "redis INFO", "param": key, "old": strings.TrimSpace(old), "new": strings.TrimSpace(nw)}})
		}
	}

	dt := at.Sub(prev.at).Seconds()
	if restarted || dt <= 0 {
		if okH && okM && hits+misses > 0 {
			add("redis.keyspace_hit_ratio", hits/(hits+misses), "ratio", nil)
		}
		return ms, changes
	}
	delta := func(key string) (float64, bool) {
		v, ok1 := infoFloat(m, key)
		p, ok2 := infoFloat(prev.info, key)
		if !ok1 || !ok2 || v < p {
			return 0, false
		}
		return v - p, true
	}
	rate := func(key, name string) {
		if d, ok := delta(key); ok {
			add(name, d/dt, "1/s", nil)
		}
	}
	rate("evicted_keys", "redis.evicted_keys_rate")
	rate("expired_keys", "redis.expired_keys_rate")
	rate("rejected_connections", "redis.rejected_connections_rate")
	dh, ok1 := delta("keyspace_hits")
	dm, ok2 := delta("keyspace_misses")
	switch {
	case ok1 && ok2 && dh+dm > 0:
		add("redis.keyspace_hit_ratio", dh/(dh+dm), "ratio", nil)
	case okH && okM && hits+misses > 0 && (!ok1 || !ok2):
		add("redis.keyspace_hit_ratio", hits/(hits+misses), "ratio", nil)
	}
	return ms, changes
}

// ---------------------------------------------------------------------------
// heavy: bounded SCAN sample for keys without TTL + SLOWLOG
// ---------------------------------------------------------------------------

const (
	scanCount      = 100 // COUNT hint per SCAN call
	maxScanCalls   = 12  // hard cap on SCAN round trips per run
	pttlBatch      = 100 // PTTL commands per pipeline
	slowlogGetSize = 10
)

type heavyCollector struct {
	inst   *instance
	sample int

	cursor       string // carried over between runs
	lastSlowID   int64
	haveSlowlog  bool
	restartsSeen int64 // inst.restarts value at the last SLOWLOG read
}

func (c *heavyCollector) Name() string { return "redis:" + c.inst.name + ":heavy" }

func (c *heavyCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	at := c.inst.now()
	res := domain.CollectResult{Target: c.inst.name, Tier: domain.TierHeavy, At: at}
	add := func(name string, v float64, unit string) {
		res.Metrics = append(res.Metrics, domain.Metric{Target: c.inst.name, Name: name, Value: v, Unit: unit, At: at})
	}
	var errs []error

	if sampled, noTTL, err := c.sampleTTL(ctx); err != nil {
		errs = append(errs, fmt.Errorf("ttl sample: %w", err))
	} else {
		add("redis.keys_sampled", float64(sampled), "count")
		if sampled > 0 {
			add("redis.keys_without_ttl_ratio", float64(noTTL)/float64(sampled), "ratio")
		}
	}

	if v, err := c.inst.cmd.Do(ctx, "SLOWLOG", "LEN"); err != nil {
		errs = append(errs, err)
	} else if n, err := asInt(v); err == nil {
		add("redis.slowlog_len", float64(n), "count")
	}

	if v, err := c.inst.cmd.Do(ctx, "SLOWLOG", "GET", slowlogGetSize); err != nil {
		errs = append(errs, err)
	} else {
		entries := parseSlowlog(v)
		// SLOWLOG ids restart from 0 after a Redis restart or SLOWLOG RESET:
		// drop the watermark so new entries are not hidden behind the old max.
		restarts := c.inst.restarts.Load()
		if c.haveSlowlog && (restarts != c.restartsSeen || newestID(entries) < c.lastSlowID) {
			c.lastSlowID = -1
		}
		c.restartsSeen = restarts
		var maxDur time.Duration
		newCount := 0
		maxID := c.lastSlowID
		for _, e := range entries {
			if !c.haveSlowlog || e.id > c.lastSlowID {
				newCount++
				if e.duration > maxDur {
					maxDur = e.duration
				}
			}
			if e.id > maxID {
				maxID = e.id
			}
		}
		if c.haveSlowlog {
			// Count of new entries among the last 10 (lower bound if > 10 happened).
			add("redis.slowlog_new", float64(newCount), "count")
		}
		add("redis.slowlog_max_ms", float64(maxDur)/float64(time.Millisecond), "ms")
		c.lastSlowID, c.haveSlowlog = maxID, true
	}

	if len(errs) == 3 {
		return res, fmt.Errorf("redis %s heavy: %w", c.inst.name, errors.Join(errs...))
	}
	if len(errs) > 0 {
		c.inst.log.Warn("heavy tier partially failed", "err", errors.Join(errs...))
	}
	return res, nil
}

// sampleTTL scans at most c.sample keys (bounded calls, bounded COUNT) and
// returns how many existing keys were sampled and how many have no TTL.
func (c *heavyCollector) sampleTTL(ctx context.Context) (sampled, noTTL int, err error) {
	cursor := c.cursor
	if cursor == "" {
		cursor = "0"
	}
	count := scanCount
	if c.sample < count {
		count = c.sample
	}
	calls := c.sample/count + 2
	if calls > maxScanCalls {
		calls = maxScanCalls
	}
	var keys []string
	for i := 0; i < calls && len(keys) < c.sample; i++ {
		v, err := c.inst.cmd.Do(ctx, "SCAN", cursor, "COUNT", count)
		if err != nil {
			return 0, 0, err
		}
		next, batch, err := parseScan(v)
		if err != nil {
			return 0, 0, err
		}
		keys = append(keys, batch...)
		cursor = next
		if cursor == "0" {
			break // end of keyspace: the next run starts over
		}
	}
	c.cursor = cursor
	if len(keys) > c.sample {
		keys = keys[:c.sample]
	}
	for start := 0; start < len(keys); start += pttlBatch {
		end := min(start+pttlBatch, len(keys))
		cmds := make([][]any, 0, end-start)
		for _, k := range keys[start:end] {
			cmds = append(cmds, []any{"PTTL", k})
		}
		vals, errs, err := c.inst.cmd.Batch(ctx, cmds)
		if err != nil {
			return 0, 0, err
		}
		for i, v := range vals {
			if errs[i] != nil {
				continue
			}
			n, err := asInt(v)
			if err != nil || n == -2 { // -2: key vanished
				continue
			}
			sampled++
			if n == -1 {
				noTTL++
			}
		}
	}
	return sampled, noTTL, nil
}

// newestID returns the highest entry id, or math.MaxInt64 when there are no
// entries (an empty log says nothing about a reset).
func newestID(entries []slowEntry) int64 {
	if len(entries) == 0 {
		return math.MaxInt64
	}
	id := entries[0].id
	for _, e := range entries[1:] {
		if e.id > id {
			id = e.id
		}
	}
	return id
}

func parseScan(v any) (string, []string, error) {
	arr, ok := v.([]any)
	if !ok || len(arr) != 2 {
		return "", nil, fmt.Errorf("SCAN: unexpected reply %T", v)
	}
	cur, err := asString(arr[0])
	if err != nil {
		return "", nil, fmt.Errorf("SCAN cursor: %w", err)
	}
	raw, ok := arr[1].([]any)
	if !ok {
		return "", nil, fmt.Errorf("SCAN keys: unexpected %T", arr[1])
	}
	keys := make([]string, 0, len(raw))
	for _, k := range raw {
		if s, err := asString(k); err == nil {
			keys = append(keys, s)
		}
	}
	return cur, keys, nil
}

type slowEntry struct {
	id       int64
	at       time.Time
	duration time.Duration
	args     []string
}

// parseSlowlog parses a raw SLOWLOG GET reply; malformed entries are skipped.
func parseSlowlog(v any) []slowEntry {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]slowEntry, 0, len(arr))
	for _, e := range arr {
		f, ok := e.([]any)
		if !ok || len(f) < 4 {
			continue
		}
		id, err1 := asInt(f[0])
		ts, err2 := asInt(f[1])
		us, err3 := asInt(f[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		var args []string
		if raw, ok := f[3].([]any); ok {
			for _, a := range raw {
				if s, err := asString(a); err == nil {
					args = append(args, s)
				} else {
					args = append(args, fmt.Sprint(a))
				}
			}
		}
		out = append(out, slowEntry{id: id, at: time.Unix(ts, 0), duration: time.Duration(us) * time.Microsecond, args: args})
	}
	return out
}
