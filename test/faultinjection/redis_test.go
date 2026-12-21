//go:build integration

package faultinjection

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// redisTarget is the cache target (read-only ACL user) at addr.
func redisTarget(addr string) string {
	return fmt.Sprintf(`  - name: cache
    type: redis
    redis:
      addr: %s
      username_env: FI_REDIS_USER
      password_env: FI_REDIS_PASS
      max_conns: 2
      scan_sample: 100
`, addr)
}

// Scenario 3a: Redis goes away (Toxiproxy proxy disabled: connections are
// closed and new ones refused) → target_down incident rooted at cache →
// proxy re-enabled → recovery.
func TestRedisDown(t *testing.T) {
	nw := newNetwork(t)
	startRedis(t, nw)
	tx := startToxiproxy(t, nw, [2]string{"redis", redisAlias + ":6379"})

	p := startPipeline(t, scenario{
		Targets: redisTarget(tx.endpoints["redis"]),
		Rules: `  - name: target_down
    target: "*"
    metric: up
    op: "=="
    value: 0
    for: 3s
`,
		Env: redisEnv(),
	})
	time.Sleep(5 * time.Second)
	if n := len(p.texts()); n != 0 {
		t.Fatalf("messages before any fault:\n%s", p.dump())
	}

	tx.setEnabled(t, "redis", false)
	id, alert := p.waitAlert(t, "root cause: cache", "target_down")
	t.Logf("alert #%d:\n%s", id, alert)

	tx.setEnabled(t, "redis", true)
	rec := p.waitRecovery(t, id, "root cause: cache", "지속 시간:")
	t.Logf("recovery:\n%s", rec)
	p.assertSilentAbout(t, unrelatedTarget)
}

// Scenario 3b: a small maxmemory with allkeys-lru and a writer filling the
// cache → memory usage pinned near 100% with evictions → redis_memory_high
// fires and the snapshot keeps Redis INFO as evidence → the writer stops
// and the cache is flushed → recovery.
func TestRedisMaxmemoryEviction(t *testing.T) {
	nw := newNetwork(t)
	rs := startRedis(t, nw)
	ctx := context.Background()
	if err := rs.admin.ConfigSet(ctx, "maxmemory-policy", "allkeys-lru").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rs.admin.ConfigSet(ctx, "maxmemory", "4mb").Err(); err != nil {
		t.Fatal(err)
	}

	p := startPipeline(t, scenario{
		Targets: redisTarget(rs.endpoint),
		Rules: `  - name: redis_memory_high
    target: cache
    metric: redis.memory_usage_percent
    op: ">"
    value: 80
    for: 3s
`,
		Env: redisEnv(),
	})

	stop := fillRedis(t, rs)
	waitUntil(t, time.Minute, "evictions to start", func() bool {
		info, err := rs.admin.Info(ctx, "stats").Result()
		return err == nil && !strings.Contains(info, "evicted_keys:0\r\n")
	})

	id, alert := p.waitAlert(t, "root cause: cache", "redis_memory_high")
	t.Logf("alert #%d:\n%s", id, alert)
	info := p.waitEvidence(t, id, domain.EvidenceRedisInfo, "redis INFO", "used_memory")
	t.Logf("INFO evidence: %s", info.Summary)

	stop()
	if err := rs.admin.FlushAll(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	rec := p.waitRecovery(t, id, "root cause: cache")
	t.Logf("recovery:\n%s", rec)
	p.assertSilentAbout(t, unrelatedTarget)
}

// fillRedis writes 4 KiB values with the admin client until stopped (or the
// test ends), keeping memory at maxmemory so evictions continue.
func fillRedis(t *testing.T, rs redisServer) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		val := strings.Repeat("x", 4096)
		for i := 0; ctx.Err() == nil; i++ {
			wctx, wcancel := context.WithTimeout(ctx, 2*time.Second)
			_ = rs.admin.Set(wctx, fmt.Sprintf("fill:%d", i), val, 0).Err()
			wcancel()
			if i%200 == 199 {
				time.Sleep(50 * time.Millisecond) // keep the writer from starving Redis
			}
		}
	}()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); wg.Wait() }) }
	t.Cleanup(stop)
	return stop
}
