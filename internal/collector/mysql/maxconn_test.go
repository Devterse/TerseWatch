package mysql

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// max_connections is read once (first metrics tick), refreshed by the heavy
// tier and right after a restart; every other metrics tick is a single
// SHOW GLOBAL STATUS round trip, and connections_usage_percent stays exact.
func TestMaxConnectionsCached(t *testing.T) {
	var mu sync.Mutex
	maxConns, uptime, varsFail := "100", "1000", false
	src := &fakeSource{answer: func(q string) ([][]string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(q, "VERSION()"):
			return [][]string{{"8.4.3"}}, nil
		case strings.HasPrefix(q, "SHOW GLOBAL STATUS"):
			return [][]string{{"Threads_connected", "40"}, {"Uptime", uptime}, {"Slow_queries", "1"}}, nil
		case strings.HasPrefix(q, "SHOW GLOBAL VARIABLES"):
			if varsFail {
				return nil, errors.New("i/o timeout")
			}
			return [][]string{{"max_connections", maxConns}}, nil
		case strings.Contains(q, "PROCESSLIST"):
			return [][]string{{"0", "0"}}, nil
		case strings.Contains(q, "INNODB_TRX"):
			return [][]string{{"0", "0", "0"}}, nil
		}
		return nil, errors.New("unexpected " + q)
	}}
	set := func(f func()) { mu.Lock(); f(); mu.Unlock() }
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	ts := newTestSet(src, clk)
	mc, hc := ts.Collectors[1].Collector, ts.Collectors[2].Collector
	ctx := context.Background()

	queries := func() []string {
		src.mu.Lock()
		defer src.mu.Unlock()
		q := src.queries
		src.queries = nil
		return q
	}
	varsQueries := func(qs []string) int {
		n := 0
		for _, q := range qs {
			if strings.HasPrefix(q, "SHOW GLOBAL VARIABLES") {
				n++
			}
		}
		return n
	}
	usage := func() float64 {
		t.Helper()
		r, err := mc.Collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m := metricMap(r.Metrics)
		if _, ok := m["mysql.max_connections"]; !ok {
			t.Fatalf("max_connections missing: %v", m)
		}
		return m["mysql.connections_usage_percent"]
	}

	// First tick: nothing cached, two round trips.
	if u := usage(); u != 40 {
		t.Fatalf("usage %v", u)
	}
	if q := queries(); len(q) != 2 || varsQueries(q) != 1 {
		t.Fatalf("first tick queries: %v", q)
	}
	// Steady ticks: one round trip, value from the cache.
	for range 3 {
		clk.t = clk.t.Add(15 * time.Second)
		set(func() { uptime = "1100" })
		if u := usage(); u != 40 {
			t.Fatalf("usage %v", u)
		}
		if q := queries(); len(q) != 1 || varsQueries(q) != 0 {
			t.Fatalf("steady tick queries: %v", q)
		}
	}
	// Heavy tier refreshes the cache.
	set(func() { maxConns = "200" })
	if _, err := hc.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if q := queries(); varsQueries(q) != 1 {
		t.Fatalf("heavy did not refresh max_connections: %v", q)
	}
	if u := usage(); u != 20 {
		t.Fatalf("usage after heavy refresh %v, want 20", u)
	}
	queries()
	// A restart (Uptime decreased) re-reads it right away.
	set(func() { maxConns, uptime = "50", "5" })
	if u := usage(); u != 80 {
		t.Fatalf("usage after restart %v, want 80", u)
	}
	if q := queries(); varsQueries(q) != 1 {
		t.Fatalf("restart did not re-read max_connections: %v", q)
	}
	// A failed heavy refresh keeps the cached value and is only partial.
	set(func() { varsFail, maxConns = true, "999" })
	if _, err := hc.Collect(ctx); err != nil {
		t.Fatalf("variables failure must be partial: %v", err)
	}
	if u := usage(); u != 80 {
		t.Fatalf("usage after failed refresh %v, want cached 80", u)
	}
}

// Without a cached value a failing variables read still fails the tick, as
// before.
func TestMetricsVariablesErrorWithoutCache(t *testing.T) {
	src := &fakeSource{answer: func(q string) ([][]string, error) {
		if strings.HasPrefix(q, "SHOW GLOBAL STATUS") {
			return [][]string{{"Threads_connected", "1"}}, nil
		}
		return nil, errors.New("denied")
	}}
	mc := newTestSet(src, &clock{t: time.Now()}).Collectors[1].Collector
	if _, err := mc.Collect(context.Background()); err == nil || !strings.Contains(err.Error(), "show global variables") {
		t.Fatalf("err = %v", err)
	}
}
