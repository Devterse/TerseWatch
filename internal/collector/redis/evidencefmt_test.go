package redis

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEvidenceFormatters(t *testing.T) {
	info := map[string]string{
		"used_memory_human": "1.00G", "maxmemory_human": "1.00G", "maxmemory_policy": "noeviction",
		"evicted_keys": "0", "connected_clients": "12", "redis_version": "7.2.4", "role": "master",
		"db0": "keys=10,expires=0,avg_ttl=0", "db1": "keys=1,expires=1,avg_ttl=5",
	}
	want := []string{
		"redis INFO memory: used_memory_human=1.00G maxmemory_human=1.00G maxmemory_policy=noeviction",
		"redis INFO stats: evicted_keys=0",
		"redis INFO clients: connected_clients=12",
		"redis INFO server: redis_version=7.2.4 role=master",
		"redis INFO keyspace: db0(keys=10,expires=0,avg_ttl=0) db1(keys=1,expires=1,avg_ttl=5)",
	}
	if got := InfoSummaries(info); !slices.Equal(got, want) {
		t.Fatalf("info:\n got %q\nwant %q", got, want)
	}
	at := time.Date(2026, 11, 20, 8, 59, 0, 0, time.FixedZone("KST", 9*3600))
	if got, w := SlowlogSummary(42, at, 250*time.Millisecond, []string{"hgetall", "user:1"}),
		"redis slowlog #42 at 2026-11-19T23:59:00Z took 250ms: HGETALL user:1"; got != w {
		t.Fatalf("slowlog %q", got)
	}
	if got, w := SlowlogSummary(1, at, time.Second, []string{"set", strings.Repeat("k", 70), "secret"}),
		"redis slowlog #1 at 2026-11-19T23:59:00Z took 1s: SET "+strings.Repeat("k", 64)+"… …(+1 args)"; got != w {
		t.Fatalf("slowlog cut %q", got)
	}
	if EmptySlowlogSummary != "redis SLOWLOG: empty" {
		t.Fatal("empty slowlog summary")
	}
	// The Snapshot items use exactly these formatters.
	items := infoItems("cache", info)
	for i, it := range items {
		if it.Summary != want[i] {
			t.Fatalf("info item %d %q", i, it.Summary)
		}
	}
	e := slowEntry{id: 42, at: at, duration: 250 * time.Millisecond, args: []string{"hgetall", "user:1"}}
	if it := slowlogItems("cache", []slowEntry{e})[0]; it.Summary != SlowlogSummary(e.id, e.at, e.duration, e.args) {
		t.Fatalf("slowlog item %q", it.Summary)
	}
}
