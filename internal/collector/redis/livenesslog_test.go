package redis

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
)

// Regression (A1 R10): see the mysql test of the same name.
func TestLivenessFailureReasonLogged(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var mu sync.Mutex
	var pingErr error
	cmd := &fakeCmd{handler: func([]any) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		return "PONG", pingErr
	}}
	set := func(err error) { mu.Lock(); pingErr = err; mu.Unlock() }
	ts := newTargetSet("cache", cmd, cmd, 100, config.Intervals{}, log, time.Now)
	lc := ts.Collectors[0].Collector

	set(errors.New("NOPERM User tersewatch has no permissions to run the 'ping' command"))
	for range 3 {
		_, _ = lc.Collect(context.Background())
	}
	set(errors.New("dial tcp 127.0.0.1:6379: connect: connection refused"))
	_, _ = lc.Collect(context.Background())
	_, _ = lc.Collect(context.Background())
	set(nil)
	_, _ = lc.Collect(context.Background())

	out := buf.String()
	if n := strings.Count(out, `level=WARN msg="redis liveness ping failed"`); n != 2 {
		t.Fatalf("want 2 Warn, got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "NOPERM") || !strings.Contains(out, "connection refused") {
		t.Fatalf("reasons missing:\n%s", out)
	}
	if n := strings.Count(out, `level=INFO msg="redis liveness recovered"`); n != 1 {
		t.Fatalf("want one Info on recovery, got %d:\n%s", n, out)
	}
}

// A1 R6: maxmemory 0 (unlimited) emits no redis.memory_usage_percent and
// warns once; a configured limit clears the warning state.
func TestMaxmemoryZeroWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var mu sync.Mutex
	info := strings.Replace(recordedInfo, "maxmemory:1000\r\n", "maxmemory:0\r\n", 1)
	cmd := &fakeCmd{handler: func(args []any) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		return info, nil
	}}
	clk := &clock{t: time.Now()}
	mc := newTargetSet("cache", cmd, cmd, 100, config.Intervals{}, log, clk.now).Collectors[1].Collector
	for range 3 {
		clk.t = clk.t.Add(15 * time.Second)
		r, err := mc.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		m := metricMap(r.Metrics)
		if _, ok := m["redis.memory_usage_percent"]; ok {
			t.Fatal("memory_usage_percent must not be reported with maxmemory 0")
		}
		if _, ok := m["redis.used_memory"]; !ok {
			t.Fatal("used_memory must still be reported")
		}
	}
	if n := strings.Count(buf.String(), MaxmemoryUnlimitedWarning); n != 1 {
		t.Fatalf("want the warning once, got %d:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("want Warn:\n%s", buf.String())
	}

	// A limit is set: percent reported, no new warning; reset to 0 warns again.
	mu.Lock()
	info = recordedInfo
	mu.Unlock()
	clk.t = clk.t.Add(15 * time.Second)
	r, _ := mc.Collect(context.Background())
	if _, ok := metricMap(r.Metrics)["redis.memory_usage_percent"]; !ok {
		t.Fatal("memory_usage_percent expected with maxmemory > 0")
	}
	mu.Lock()
	info = strings.Replace(recordedInfo, "maxmemory:1000\r\n", "maxmemory:0\r\n", 1)
	mu.Unlock()
	clk.t = clk.t.Add(15 * time.Second)
	_, _ = mc.Collect(context.Background())
	if n := strings.Count(buf.String(), MaxmemoryUnlimitedWarning); n != 2 {
		t.Fatalf("want a second warning after reset to 0, got %d", n)
	}
}
