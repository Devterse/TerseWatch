package redis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// recordedInfo is an abridged INFO reply captured from Redis 7.2.
const recordedInfo = "# Server\r\nredis_version:7.2.5\r\nuptime_in_seconds:1000\r\nrole:master\r\n" +
	"# Clients\r\nconnected_clients:12\r\nblocked_clients:1\r\nmaxclients:10000\r\n" +
	"# Memory\r\nused_memory:800\r\nused_memory_human:800B\r\nused_memory_peak_human:1K\r\n" +
	"maxmemory:1000\r\nmaxmemory_human:1000B\r\nmaxmemory_policy:noeviction\r\nmem_fragmentation_ratio:1.25\r\n" +
	"# Stats\r\ninstantaneous_ops_per_sec:150\r\nevicted_keys:10\r\nexpired_keys:100\r\n" +
	"keyspace_hits:900\r\nkeyspace_misses:100\r\nrejected_connections:0\r\ntotal_connections_received:50\r\n" +
	"# Keyspace\r\ndb0:keys=40,expires=10,avg_ttl=0\r\ndb1:keys=2,expires=2,avg_ttl=5\r\n"

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// fakeCmd answers allowed commands from a handler; every call is checked by
// the same allowlist as the real client.
type fakeCmd struct {
	mu      sync.Mutex
	calls   [][]any
	handler func(args []any) (any, error)
	stats   poolStats
}

func (f *fakeCmd) Do(_ context.Context, args ...any) (any, error) {
	if err := checkAllowed(args); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	return f.handler(args)
}

func (f *fakeCmd) Batch(ctx context.Context, cmds [][]any) ([]any, []error, error) {
	vals := make([]any, len(cmds))
	errs := make([]error, len(cmds))
	for i, c := range cmds {
		vals[i], errs[i] = f.Do(ctx, c...)
	}
	return vals, errs, nil
}

func (f *fakeCmd) Close() error { return nil }

func (f *fakeCmd) PoolStats() poolStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats
}

func newTestSet(cmd commander, clk *clock, sample int) domain.TargetSet {
	return newTargetSet("cache", cmd, cmd, sample, config.Intervals{}, discard(), clk.now)
}

func metricMap(ms []domain.Metric) map[string]domain.Metric {
	out := map[string]domain.Metric{}
	for _, m := range ms {
		out[m.Name] = m
	}
	return out
}

func TestParseInfo(t *testing.T) {
	m := parseInfo(recordedInfo)
	if m["maxmemory_policy"] != "noeviction" || m["used_memory"] != "800" {
		t.Fatalf("parse: %v", m)
	}
	keys, exp, ok := keyspaceTotals(m)
	if !ok || keys != 42 || exp != 12 {
		t.Fatalf("keyspace: %v %v %v", keys, exp, ok)
	}
}

func TestMetricsAndChanges(t *testing.T) {
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	info := recordedInfo
	cmd := &fakeCmd{handler: func(args []any) (any, error) { return info, nil }}
	mc := newTestSet(cmd, clk, 100).Collectors[1].Collector
	r, err := mc.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := metricMap(r.Metrics)
	if m["redis.memory_usage_percent"].Value != 80 {
		t.Errorf("usage: %v", m["redis.memory_usage_percent"])
	}
	for _, x := range r.Metrics {
		if len(x.Labels) != 0 {
			t.Errorf("redis metrics must carry no volatile labels: %+v", x)
		}
	}
	if m["redis.keyspace_hit_ratio"].Value != 0.9 || m["redis.keys"].Value != 42 {
		t.Errorf("ratio/keys: %v", m)
	}
	if _, ok := m["redis.evicted_keys_rate"]; ok || len(r.Changes) != 0 {
		t.Error("no rates/changes on the first sample")
	}

	clk.t = clk.t.Add(10 * time.Second)
	info = strings.NewReplacer("evicted_keys:10", "evicted_keys:60", "uptime_in_seconds:1000", "uptime_in_seconds:1010",
		"keyspace_hits:900", "keyspace_hits:950", "keyspace_misses:100", "keyspace_misses:150",
		"maxmemory_policy:noeviction", "maxmemory_policy:allkeys-lru").Replace(recordedInfo)
	r, _ = mc.Collect(context.Background())
	m = metricMap(r.Metrics)
	if m["redis.evicted_keys_rate"].Value != 5 {
		t.Errorf("eviction rate: %v", m["redis.evicted_keys_rate"])
	}
	if m["redis.keyspace_hit_ratio"].Value != 0.5 {
		t.Errorf("interval hit ratio: %v", m["redis.keyspace_hit_ratio"])
	}
	if len(r.Changes) != 1 || r.Changes[0].Kind != domain.ChangeConfigChange ||
		r.Changes[0].Detail["old"] != "noeviction" || r.Changes[0].Detail["new"] != "allkeys-lru" {
		t.Fatalf("policy change: %+v", r.Changes)
	}

	clk.t = clk.t.Add(10 * time.Second)
	info = strings.NewReplacer("uptime_in_seconds:1000", "uptime_in_seconds:2", "evicted_keys:10", "evicted_keys:0",
		"maxmemory_policy:noeviction", "maxmemory_policy:allkeys-lru").Replace(recordedInfo)
	r, _ = mc.Collect(context.Background())
	if len(r.Changes) != 1 || r.Changes[0].Kind != domain.ChangeProcessRestart {
		t.Fatalf("restart: %+v", r.Changes)
	}
	if _, ok := metricMap(r.Metrics)["redis.evicted_keys_rate"]; ok {
		t.Error("rates must be skipped after a restart")
	}
	clk.t = clk.t.Add(10 * time.Second)
	info = strings.NewReplacer("uptime_in_seconds:1000", "uptime_in_seconds:12", "evicted_keys:10", "evicted_keys:0",
		"maxmemory_policy:noeviction", "maxmemory_policy:allkeys-lru").Replace(recordedInfo)
	r, _ = mc.Collect(context.Background())
	if len(r.Changes) != 0 {
		t.Fatalf("duplicate change: %+v", r.Changes)
	}
}

func TestLiveness(t *testing.T) {
	var fail atomic.Bool
	cmd := &fakeCmd{handler: func([]any) (any, error) {
		if fail.Load() {
			return nil, errors.New("dial tcp: connection refused")
		}
		return "PONG", nil
	}}
	lc := newTestSet(cmd, &clock{t: time.Now()}, 100).Collectors[0].Collector
	if r, err := lc.Collect(context.Background()); err != nil || !*r.Up {
		t.Fatalf("up: %v %v", r, err)
	}
	fail.Store(true)
	if r, err := lc.Collect(context.Background()); err != nil || *r.Up {
		t.Fatalf("down: %v %v", r, err)
	}
}

func TestCheckAllowed(t *testing.T) {
	allowed := [][]any{
		{"PING"}, {"info"}, {"INFO", "memory"}, {"SLOWLOG", "GET", 10}, {"slowlog", "len"},
		{"SLOWLOG", "GET"}, {"SCAN", "0", "COUNT", 100}, {"SCAN", "17", "MATCH", "user:*", "COUNT", "50"},
		{"PTTL", "k"}, {"HELLO", "3"}, {"AUTH", "pw"}, {"SELECT", 0},
	}
	for _, a := range allowed {
		if err := checkAllowed(a); err != nil {
			t.Errorf("%v refused: %v", a, err)
		}
	}
	refused := [][]any{
		{}, {"FLUSHALL"}, {"FLUSHDB"}, {"DEL", "k"}, {"SET", "k", "v"}, {"KEYS", "*"}, {"CONFIG", "SET", "maxmemory", "1"},
		{"CONFIG", "GET", "requirepass"}, {"CONFIG", "GET", "*"}, {"CONFIG", "RESETSTAT"}, {"SLOWLOG", "RESET"},
		{"SLOWLOG", "GET", 100000}, {"SCAN", "0"}, {"SCAN", "0", "COUNT", 100000}, {"SCAN", "0", "COUNT"},
		{"MEMORY", "USAGE", "k", "SAMPLES", 0}, {"MEMORY", "DOCTOR"}, {"CLIENT", "LIST"}, {"CLIENT", "KILL", "x"},
		{"SHUTDOWN"}, {"DEBUG", "SLEEP", 1}, {"EVAL", "return 1", 0}, {"MONITOR"}, {"SAVE"}, {"BGSAVE"},
		{"EXPIRE", "k", 1}, {"PTTL"}, {"PTTL", "a", "b"}, {"SUBSCRIBE", "c"},
		// Read-only but never sent by the collector: trimmed (least privilege).
		{"DBSIZE"}, {"TTL", "k"}, {"TYPE", "k"}, {"MEMORY", "USAGE", "k"}, {"MEMORY", "USAGE", "k", "SAMPLES", 5},
		{"CONFIG", "GET", "maxmemory"}, {"config", "get", "maxmemory-policy"},
	}
	for _, a := range refused {
		if err := checkAllowed(a); !errors.Is(err, ErrCommandNotAllowed) {
			t.Errorf("%v not refused", a)
		}
	}
}

// TestHookRefusesBeforeNetwork uses a real go-redis client whose dialer
// records attempts: refused commands must fail without any dial.
func TestHookRefusesBeforeNetwork(t *testing.T) {
	var dials atomic.Int32
	opts := clientOptions(&config.RedisTarget{Addr: "127.0.0.1:1", MaxConns: 7}, "", "", time.Second, 7)
	opts.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("test: dial blocked")
	}
	c := goredis.NewClient(opts)
	c.AddHook(allowlistHook{})
	defer c.Close()
	ctx := context.Background()

	if err := c.FlushAll(ctx).Err(); !errors.Is(err, ErrCommandNotAllowed) {
		t.Errorf("FLUSHALL: %v", err)
	}
	if err := c.Del(ctx, "k").Err(); !errors.Is(err, ErrCommandNotAllowed) {
		t.Errorf("DEL: %v", err)
	}
	if err := c.ConfigSet(ctx, "maxmemory", "1").Err(); !errors.Is(err, ErrCommandNotAllowed) {
		t.Errorf("CONFIG SET: %v", err)
	}
	if err := c.Keys(ctx, "*").Err(); !errors.Is(err, ErrCommandNotAllowed) {
		t.Errorf("KEYS: %v", err)
	}
	_, err := c.Pipelined(ctx, func(p goredis.Pipeliner) error {
		p.Get(ctx, "a")
		p.Set(ctx, "a", "b", 0)
		return nil
	})
	if !errors.Is(err, ErrCommandNotAllowed) {
		t.Errorf("pipeline with SET: %v", err)
	}
	g := &guardedClient{c: c}
	if _, err := g.Do(ctx, "FLUSHDB"); !errors.Is(err, ErrCommandNotAllowed) {
		t.Errorf("guarded FLUSHDB: %v", err)
	}
	if _, _, err := g.Batch(ctx, [][]any{{"PTTL", "a"}, {"DEL", "a"}}); !errors.Is(err, ErrCommandNotAllowed) {
		t.Errorf("guarded batch DEL: %v", err)
	}
	if n := dials.Load(); n != 0 {
		t.Fatalf("refused commands dialed %d times", n)
	}
	// An allowed command does reach the dialer (proving the hook passes it on).
	_ = c.Ping(ctx).Err()
	if dials.Load() == 0 {
		t.Fatal("allowed PING never dialed")
	}
}

func TestClientOptionsCapped(t *testing.T) {
	o := clientOptions(&config.RedisTarget{Addr: "x:1", MaxConns: 9}, "", "pw", 3*time.Second, 9)
	if o.PoolSize != 2 || o.MaxActiveConns != 2 || o.MaxIdleConns != 2 || o.PipelinePoolSize >= 0 || o.MaxRetries != -1 {
		t.Fatalf("pool options: %+v", o)
	}
	if o.ReadTimeout != 3*time.Second || !o.DisableIdentity {
		t.Fatalf("timeouts/identity: %+v", o)
	}
}

func TestNewPasswordEnv(t *testing.T) {
	tg := config.Target{Name: "cache", Type: config.TypeRedis, Redis: &config.RedisTarget{Addr: "127.0.0.1:1", PasswordEnv: "REDIS_PW", MaxConns: 1, ScanSample: 50}}
	if _, err := New(tg, config.Intervals{}, func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "REDIS_PW") {
		t.Fatalf("missing password env: %v", err)
	}
	ts, err := New(tg, config.Intervals{}, func(k string) string { return "s3cret" })
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	if len(ts.Collectors) != 3 || ts.Snapshotter == nil {
		t.Fatalf("set: %+v", ts)
	}
	// Collect against a closed port: the error must not contain the password.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = ts.Collectors[1].Collector.Collect(ctx)
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks password or is nil: %v", err)
	}
}

// keyspaceFake simulates a keyspace of n keys; every third key has no TTL.
func keyspaceFake(n int) *fakeCmd {
	return &fakeCmd{handler: func(args []any) (any, error) {
		switch strings.ToUpper(fmt.Sprint(args[0])) {
		case "SCAN":
			cur, _ := strconv.Atoi(fmt.Sprint(args[1]))
			count, _ := strconv.Atoi(fmt.Sprint(args[3]))
			var keys []any
			end := min(cur+count, n)
			for i := cur; i < end; i++ {
				keys = append(keys, fmt.Sprintf("k%d", i))
			}
			next := strconv.Itoa(end)
			if end >= n {
				next = "0"
			}
			return []any{next, keys}, nil
		case "PTTL":
			i, _ := strconv.Atoi(strings.TrimPrefix(fmt.Sprint(args[1]), "k"))
			if i%3 == 0 {
				return int64(-1), nil
			}
			return int64(60000), nil
		case "SLOWLOG":
			if strings.ToUpper(fmt.Sprint(args[1])) == "LEN" {
				return int64(2), nil
			}
			return []any{
				[]any{int64(7), int64(1700000000), int64(25000), []any{"HGETALL", "user:1"}, "10.0.0.1:5000", ""},
				[]any{int64(6), int64(1699999990), int64(12000), []any{"SET", "session:abc", "secret-value"}, "10.0.0.1:5000", ""},
			}, nil
		}
		return nil, errors.New("unexpected")
	}}
}

func TestHeavyBoundedScan(t *testing.T) {
	cmd := keyspaceFake(100000)
	hc := newTestSet(cmd, &clock{t: time.Now()}, 200).Collectors[2].Collector
	r, err := hc.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := metricMap(r.Metrics)
	if m["redis.keys_sampled"].Value != 200 {
		t.Fatalf("sampled: %v", m["redis.keys_sampled"])
	}
	ratio := m["redis.keys_without_ttl_ratio"].Value
	if ratio < 0.3 || ratio > 0.37 {
		t.Fatalf("ratio: %v", ratio)
	}
	scans := 0
	for _, c := range cmd.calls {
		if c[0] == "SCAN" {
			scans++
			if c[2] != "COUNT" || c[3].(int) > maxScanCount {
				t.Fatalf("unbounded SCAN: %v", c)
			}
		}
	}
	if scans > maxScanCalls || scans != 2 {
		t.Fatalf("scan calls: %d", scans)
	}
	// The cursor continues on the next run.
	if _, err := hc.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	var cursors []string
	for _, c := range cmd.calls {
		if c[0] == "SCAN" {
			cursors = append(cursors, fmt.Sprint(c[1]))
		}
	}
	if cursors[2] != "200" {
		t.Fatalf("cursor not carried over: %v", cursors)
	}
	if m["redis.slowlog_len"].Value != 2 || m["redis.slowlog_max_ms"].Value != 25 {
		t.Fatalf("slowlog: %v", m)
	}
}

func TestHeavySmallKeyspaceStopsAtEnd(t *testing.T) {
	cmd := keyspaceFake(30)
	hc := newTestSet(cmd, &clock{t: time.Now()}, 1000).Collectors[2].Collector
	r, err := hc.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := metricMap(r.Metrics)["redis.keys_sampled"].Value; v != 30 {
		t.Fatalf("sampled %v", v)
	}
	scans := 0
	for _, c := range cmd.calls {
		if c[0] == "SCAN" {
			scans++
		}
	}
	if scans != 1 {
		t.Fatalf("must stop at cursor 0, scans=%d", scans)
	}
}

func TestSnapshot(t *testing.T) {
	ks := keyspaceFake(10)
	cmd := &fakeCmd{handler: func(args []any) (any, error) {
		if args[0] == "INFO" {
			return recordedInfo, nil
		}
		return ks.handler(args)
	}}
	ev, err := newTestSet(cmd, &clock{t: time.Now()}, 100).Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, it := range ev.Items {
		all = append(all, it.Summary)
	}
	joined := strings.Join(all, "\n")
	for _, want := range []string{"maxmemory_policy=noeviction", "evicted_keys=10", "connected_clients=12", "db0(keys=40", "HGETALL user:1", "SET session:abc …(+1 args)"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "secret-value") {
		t.Error("slowlog value leaked into evidence")
	}
}

func TestParseSlowlogMalformed(t *testing.T) {
	if got := parseSlowlog("nope"); got != nil {
		t.Fatal(got)
	}
	got := parseSlowlog([]any{[]any{"x"}, []any{int64(1), int64(2), int64(3), []any{"GET", "k"}}})
	if len(got) != 1 || got[0].duration != 3*time.Microsecond {
		t.Fatalf("%+v", got)
	}
}

func TestNewUsernameEnv(t *testing.T) {
	tg := config.Target{Name: "cache", Type: config.TypeRedis, Redis: &config.RedisTarget{
		Addr: "127.0.0.1:1", UsernameEnv: "REDIS_USER", PasswordEnv: "REDIS_PW", MaxConns: 1, ScanSample: 50}}
	env := map[string]string{"REDIS_PW": "s3cret"}
	getenv := func(k string) string { return env[k] }
	if _, err := New(tg, config.Intervals{}, getenv); err == nil || !strings.Contains(err.Error(), "REDIS_USER") {
		t.Fatalf("missing username env: %v", err)
	}
	env["REDIS_USER"] = "tw-ro"
	ts, err := New(tg, config.Intervals{}, getenv)
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	o := ts.Snapshotter.(*snapshotter).inst.cmd.(*guardedClient).c.Options()
	if o.Username != "tw-ro" || o.Password != "s3cret" {
		t.Fatalf("credentials not passed: user=%q", o.Username)
	}
	// Without username_env the default user is used.
	tg.Redis.UsernameEnv = ""
	ts2, err := New(tg, config.Intervals{}, getenv)
	if err != nil {
		t.Fatal(err)
	}
	defer ts2.Close()
	if u := ts2.Snapshotter.(*snapshotter).inst.cmd.(*guardedClient).c.Options().Username; u != "" {
		t.Fatalf("unexpected username %q", u)
	}
}

func TestLivenessPoolBusyRule(t *testing.T) {
	clk := &clock{t: time.Now()}
	busy := func(r domain.CollectResult) (float64, bool) {
		for _, m := range r.Metrics {
			if m.Name == "redis.liveness_pool_busy" {
				return m.Value, true
			}
		}
		return 0, false
	}
	poolTimeout := func([]any) (any, error) { return nil, goredis.ErrPoolTimeout }

	// Shared single connection in use, PING hits the pool timeout => Up=true, busy=1.
	cmd := &fakeCmd{handler: poolTimeout, stats: poolStats{InUse: 1, PoolSize: 1}}
	r, _ := newTestSet(cmd, clk, 100).Collectors[0].Collector.Collect(context.Background())
	if !*r.Up {
		t.Fatal("busy shared pool must not report down")
	}
	if v, ok := busy(r); !ok || v != 1 {
		t.Fatalf("busy metric %v %v", v, ok)
	}

	// Connection refused with a free pool => down.
	cmd = &fakeCmd{handler: func([]any) (any, error) { return nil, errors.New("dial tcp: connection refused") }, stats: poolStats{PoolSize: 1}}
	r, _ = newTestSet(cmd, clk, 100).Collectors[0].Collector.Collect(context.Background())
	if *r.Up {
		t.Fatal("refused must report down")
	}

	// Dedicated liveness client: pool timeout is a real down.
	main := &fakeCmd{handler: func([]any) (any, error) { return "PONG", nil }}
	live := &fakeCmd{handler: poolTimeout, stats: poolStats{InUse: 1, PoolSize: 1}}
	ts := newTargetSet("cache", main, live, 100, config.Intervals{}, discard(), clk.now)
	r, _ = ts.Collectors[0].Collector.Collect(context.Background())
	if *r.Up {
		t.Fatal("dedicated liveness timeout must report down")
	}
	if len(main.calls) != 0 || len(live.calls) != 1 {
		t.Fatal("PING must use the dedicated liveness client")
	}
}

func TestOpenClientsSplitBudget(t *testing.T) {
	r := &config.RedisTarget{Addr: "127.0.0.1:1", MaxConns: 2}
	main, live := openClients(r, "", "", time.Second)
	defer main.Close()
	defer live.Close()
	if main == live {
		t.Fatal("max_conns=2 must give liveness its own client")
	}
	total := main.(*guardedClient).c.Options().PoolSize + live.(*guardedClient).c.Options().PoolSize
	totalActive := main.(*guardedClient).c.Options().MaxActiveConns + live.(*guardedClient).c.Options().MaxActiveConns
	if total != 2 || totalActive != 2 {
		t.Fatalf("total pool=%d active=%d, want 2", total, totalActive)
	}
	r.MaxConns = 1
	m1, l1 := openClients(r, "", "", time.Second)
	defer m1.Close()
	if m1 != l1 || m1.(*guardedClient).c.Options().PoolSize != 1 {
		t.Fatal("max_conns=1 must share one 1-connection client")
	}
}

// slowlogFake returns the given entries for SLOWLOG GET and INFO with the
// given uptime.
func slowlogFake(entries *[]any, uptime *int) *fakeCmd {
	return &fakeCmd{handler: func(args []any) (any, error) {
		switch strings.ToUpper(fmt.Sprint(args[0])) {
		case "INFO":
			return fmt.Sprintf("uptime_in_seconds:%d\r\n", *uptime), nil
		case "SCAN":
			return []any{"0", []any{}}, nil
		case "SLOWLOG":
			if strings.ToUpper(fmt.Sprint(args[1])) == "LEN" {
				return int64(len(*entries)), nil
			}
			return *entries, nil
		}
		return nil, errors.New("unexpected")
	}}
}

func slow(id int64, ms int64) any {
	return []any{id, int64(1700000000), ms * 1000, []any{"GET", "k"}}
}

func TestSlowlogWatermarkResets(t *testing.T) {
	entries := []any{slow(500, 5), slow(499, 5)}
	uptime := 1000
	cmd := slowlogFake(&entries, &uptime)
	ts := newTestSet(cmd, &clock{t: time.Now()}, 10)
	mc, hc := ts.Collectors[1].Collector, ts.Collectors[2].Collector
	get := func() map[string]domain.Metric {
		r, err := hc.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return metricMap(r.Metrics)
	}
	_, _ = mc.Collect(context.Background())
	get()

	// SLOWLOG RESET (no restart): ids start again at 0.
	entries = []any{slow(1, 40), slow(0, 30)}
	m := get()
	if m["redis.slowlog_new"].Value != 2 || m["redis.slowlog_max_ms"].Value != 40 {
		t.Fatalf("after reset: new=%v max=%v", m["redis.slowlog_new"].Value, m["redis.slowlog_max_ms"].Value)
	}
	// Steady: no duplicates.
	if m = get(); m["redis.slowlog_new"].Value != 0 {
		t.Fatalf("duplicate count: %v", m["redis.slowlog_new"].Value)
	}

	// Restart detected by the metrics tier; new ids happen to exceed the old
	// watermark only partially (ids 0..2 < 1 is false for 2): still counted.
	uptime = 5
	_, _ = mc.Collect(context.Background())
	entries = []any{slow(2, 70), slow(1, 10), slow(0, 10)}
	m = get()
	if m["redis.slowlog_new"].Value != 3 || m["redis.slowlog_max_ms"].Value != 70 {
		t.Fatalf("after restart: new=%v max=%v", m["redis.slowlog_new"].Value, m["redis.slowlog_max_ms"].Value)
	}
	// Empty log after reset does not reset the watermark by itself.
	entries = nil
	if m = get(); m["redis.slowlog_new"].Value != 0 {
		t.Fatalf("empty: %v", m["redis.slowlog_new"].Value)
	}
}
