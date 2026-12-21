package docker

import (
	"context"
	"fmt"
	"testing"

	"github.com/Devterse/TerseWatch/internal/config"
)

// bigDaemon serves n running containers named c00..c(n-1).
func bigDaemon(tb testing.TB, n int) (*fakeDaemon, string) {
	d, srv := newDaemon(tb)
	d.list = nil
	for i := range n {
		id, name := fmt.Sprintf("id%03d", i), fmt.Sprintf("c%03d", i)
		d.list = append(d.list, containerSummary{ID: id, Names: []string{"/" + name}})
		d.inspect[id] = inspectOf(id, name, "img:1", "sha256:3333", 0, "2026-01-01T00:00:00Z", true, "")
		d.stats[id] = statsOf(uint64(1000+i), 10_000, 2, 100, 0, 1000)
	}
	return d, srv.URL
}

func watchAll(n int) []string {
	var names []string
	for i := range n {
		names = append(names, fmt.Sprintf("c%03d", i))
	}
	return names
}

// BenchmarkMetricsCollect50 measures one metrics tick over 50 configured
// containers against the httptest Engine API.
func BenchmarkMetricsCollect50(b *testing.B) {
	d, url := bigDaemon(b, 50)
	ts, err := New(target(url, watchAll(50)...), config.Intervals{}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer ts.Close()
	mc := ts.Collectors[1].Collector
	ctx := context.Background()
	if _, err := mc.Collect(ctx); err != nil {
		b.Fatal(err)
	}
	d.requests.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := mc.Collect(ctx); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(d.requests.Load())/float64(b.N), "req/op")
}

// BenchmarkMetricsCollect10of200 measures one metrics tick watching 10 of
// 200 containers on the host (the list response is what the filter shrinks).
func BenchmarkMetricsCollect10of200(b *testing.B) {
	d, url := bigDaemon(b, 200)
	ts, err := New(target(url, watchAll(10)...), config.Intervals{}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer ts.Close()
	mc := ts.Collectors[1].Collector
	ctx := context.Background()
	if _, err := mc.Collect(ctx); err != nil {
		b.Fatal(err)
	}
	d.requests.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := mc.Collect(ctx); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(d.requests.Load())/float64(b.N), "req/op")
}
