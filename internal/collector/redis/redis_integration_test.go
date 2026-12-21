//go:build integration

package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// TestIntegrationRedis creates the read-only ACL user of deploy/redis-acl.txt
// (the exact shipped line, "tersewatch"; used via
// username_env/password_env) and verifies metrics, sampling, snapshot, write
// refusal and the pool cap.
func TestIntegrationRedis(t *testing.T) {
	ctx := context.Background()
	ctr, err := tcredis.Run(ctx, "redis:7.4")
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := ctr.PortEndpoint(ctx, "6379/tcp", "")
	if err != nil {
		t.Fatal(err)
	}

	admin := goredis.NewClient(&goredis.Options{Addr: addr})
	defer admin.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// The exact line shipped in deploy/redis-acl.txt (user "tersewatch"),
	// with the placeholder password replaced.
	var acl []any
	for _, tok := range shippedACL(t) {
		if tok == ">CHANGE_ME" {
			tok = ">pw"
		}
		acl = append(acl, tok)
	}
	if acl[0] != "SETUSER" || acl[1] != "tersewatch" {
		t.Fatalf("unexpected shipped ACL line: %v", acl)
	}
	must(admin.Do(ctx, append([]any{"ACL"}, acl...)...).Err())
	must(admin.ConfigSet(ctx, "slowlog-log-slower-than", "0").Err())
	must(admin.ConfigSet(ctx, "maxmemory", "64mb").Err())
	for i := 0; i < 50; i++ {
		must(admin.Set(ctx, fmt.Sprintf("ttl:%d", i), "v", time.Hour).Err())
		must(admin.Set(ctx, fmt.Sprintf("forever:%d", i), "v", 0).Err())
	}

	tg := config.Target{Name: "cache", Type: config.TypeRedis, Redis: &config.RedisTarget{
		Addr: addr, UsernameEnv: "TW_REDIS_USER", PasswordEnv: "TW_REDIS_PW", MaxConns: 2, ScanSample: 1000}}
	ts, err := New(tg, config.Intervals{Timeout: config.Duration(5 * time.Second)}, func(k string) string {
		switch k {
		case "TW_REDIS_USER":
			return "tersewatch"
		case "TW_REDIS_PW":
			return "pw"
		}
		return ""
	})
	must(err)
	defer ts.Close()

	collect := func(i int) domain.CollectResult {
		t.Helper()
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		r, err := ts.Collectors[i].Collector.Collect(cctx)
		if err != nil {
			t.Fatalf("%s: %v", ts.Collectors[i].Collector.Name(), err)
		}
		return r
	}
	if r := collect(0); r.Up == nil || !*r.Up {
		t.Fatal("liveness: expected up")
	}
	collect(1)
	time.Sleep(time.Second)
	m := map[string]domain.Metric{}
	for _, x := range collect(1).Metrics {
		m[x.Name] = x
	}
	if m["redis.keys"].Value != 100 || m["redis.memory_usage_percent"].Value <= 0 {
		t.Errorf("metrics: %+v", m)
	}
	if len(m["redis.maxmemory"].Labels) != 0 {
		t.Error("redis.maxmemory must not carry volatile labels")
	}
	h := map[string]float64{}
	for _, x := range collect(2).Metrics {
		h[x.Name] = x.Value
	}
	if h["redis.keys_sampled"] != 100 || h["redis.keys_without_ttl_ratio"] != 0.5 {
		t.Errorf("sampling: %v", h)
	}
	if h["redis.slowlog_len"] == 0 {
		t.Errorf("slowlog: %v", h)
	}

	ev, err := ts.Snapshotter.Snapshot(ctx)
	must(err)
	var sawInfo, sawSlow bool
	for _, it := range ev.Items {
		if it.Kind == domain.EvidenceRedisInfo && strings.Contains(it.Summary, "maxmemory_policy=") {
			sawInfo = true
		}
		if it.Kind == domain.EvidenceQuery && strings.HasPrefix(it.Summary, "redis slowlog") {
			sawSlow = true
		}
	}
	if !sawInfo || !sawSlow {
		t.Errorf("snapshot info=%v slowlog=%v: %+v", sawInfo, sawSlow, ev.Items)
	}

	// Everything the collector sent so far was permitted by the shipped ACL.
	if entries, err := admin.Do(ctx, "ACL", "LOG").Slice(); err != nil || len(entries) != 0 {
		t.Errorf("shipped ACL denied a collector command (ACL LOG): %v %v", entries, err)
	}

	// Writes: refused by our guard before the network, and by the server ACL.
	g := ts.Snapshotter.(*snapshotter).inst.cmd
	for _, args := range [][]any{{"FLUSHALL"}, {"SET", "a", "b"}, {"CONFIG", "SET", "maxmemory", "1"}, {"KEYS", "*"}, {"DEL", "ttl:1"}} {
		if _, err := g.Do(ctx, args...); !errors.Is(err, ErrCommandNotAllowed) {
			t.Errorf("guard let %v through: %v", args, err)
		}
	}
	raw := goredis.NewClient(&goredis.Options{Addr: addr, Username: "tersewatch", Password: "pw"})
	defer raw.Close()
	if err := raw.Set(ctx, "a", "b", 0).Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Errorf("server ACL allowed SET: %v", err)
	}
	if n, _ := admin.DBSize(ctx).Result(); n != 100 {
		t.Errorf("dataset modified: dbsize=%d", n)
	}
	raw.Close()

	// Hammer all tiers concurrently and check the connection count. Like the
	// scheduler, each tier's collector runs sequentially in its own goroutine
	// (domain.Collector: never concurrently with itself); the tiers overlap
	// each other and several concurrent Snapshot calls.
	var wg sync.WaitGroup
	for _, sc := range ts.Collectors {
		wg.Add(1)
		go func(c domain.Collector) {
			defer wg.Done()
			for range 3 {
				cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, _ = c.Collect(cctx)
				cancel()
			}
		}(sc.Collector)
	}
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, _ = ts.Snapshotter.Snapshot(cctx)
		}()
	}
	wg.Wait()
	list, err := admin.ClientList(ctx).Result()
	must(err)
	n := 0
	for _, line := range strings.Split(list, "\n") {
		if strings.Contains(line, " user=tersewatch ") {
			n++
		}
	}
	if n > 2 {
		t.Fatalf("collector holds %d connections, want <= 2\n%s", n, list)
	}
}
