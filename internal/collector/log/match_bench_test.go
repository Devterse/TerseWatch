package logcollector

import "testing"

var benchNonMatching = []byte("2026-12-20 10:00:00.123 INFO  [http-nio-8080-exec-7] c.k.t.api.OrderController : GET /api/orders/42 200 12ms user=1234")

// BenchmarkMatchNonMatching measures the per-line cost of the default
// pattern on a line that does not match (the common case for a busy log).
func BenchmarkMatchNonMatching(b *testing.B) {
	c, err := newCollector("t", "/nonexistent", nil, 0)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if c.match(benchNonMatching) {
			b.Fatal("unexpected match")
		}
	}
}

// BenchmarkMatchMatching measures the default pattern on a matching line.
func BenchmarkMatchMatching(b *testing.B) {
	c, err := newCollector("t", "/nonexistent", nil, 0)
	if err != nil {
		b.Fatal(err)
	}
	line := []byte("2026-12-20 10:00:00.123 ERROR [http-nio-8080-exec-7] c.k.t.api.OrderController : boom")
	b.ReportAllocs()
	for b.Loop() {
		if !c.match(line) {
			b.Fatal("expected match")
		}
	}
}
