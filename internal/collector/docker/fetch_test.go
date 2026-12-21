package docker

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
)

func TestListPathFilter(t *testing.T) {
	p, err := listPath(nil)
	if err != nil || p != "/containers/json?all=1" {
		t.Fatalf("no names: %q %v", p, err)
	}
	p, err = listPath([]string{"terselog-app", "a.b"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(p)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("all") != "1" || q.Get("filters") != `{"name":["^/terselog-app$","^/a\\.b$"]}` {
		t.Fatalf("query %v", q)
	}
}

// The daemon receives the exact-name filter and only the configured
// containers are inspected; a name that is a prefix of another is not
// confused with it.
func TestMetricsUseServerSideNameFilter(t *testing.T) {
	d, url := bigDaemon(t, 30)
	d.list = append(d.list, containerSummary{ID: "x", Names: []string{"/c001-sidecar"}})
	ts, err := New(target(url, "c001", "c007"), config.Intervals{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	d.requests.Store(0)
	r, err := ts.Collectors[1].Collector.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n := d.requests.Load(); n != 1+2*2 {
		t.Fatalf("requests per tick = %d, want 5 (list + 2×(inspect+stats))", n)
	}
	d.mu.Lock()
	q := d.listQueries[len(d.listQueries)-1]
	d.mu.Unlock()
	if !strings.Contains(q, "filters=") {
		t.Fatalf("list query has no filter: %q", q)
	}
	seen := map[string]bool{}
	for _, m := range r.Metrics {
		seen[m.Labels["container"]] = true
	}
	if len(seen) != 2 || !seen["c001"] || !seen["c007"] {
		t.Fatalf("containers collected: %v", seen)
	}
}

// concEngine records the peak number of concurrent Inspect/Stats calls.
type concEngine struct {
	fakeEngine
	cur, peak atomic.Int32
}

func (e *concEngine) enter() func() {
	n := e.cur.Add(1)
	for {
		p := e.peak.Load()
		if n <= p || e.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(2 * time.Millisecond)
	return func() { e.cur.Add(-1) }
}

func (e *concEngine) Inspect(ctx context.Context, id string) (containerInspect, error) {
	defer e.enter()()
	return e.fakeEngine.Inspect(ctx, id)
}

func (e *concEngine) Stats(ctx context.Context, id string) (containerStats, error) {
	defer e.enter()()
	return e.fakeEngine.Stats(ctx, id)
}

// Inspect+Stats run at most two at a time and the result is identical
// (same metric order) on every run.
func TestFetchConcurrencyAndDeterministicOrder(t *testing.T) {
	eng := &concEngine{fakeEngine: fakeEngine{inspect: map[string]containerInspect{}}}
	for _, n := range []string{"e", "b", "d", "a", "c", "f"} {
		eng.list = append(eng.list, containerSummary{ID: n, Names: []string{"/" + n}})
		eng.inspect[n] = inspectOf(n, n, "app:1", "sha256:"+n, 0, "2026-01-01T00:00:00Z", true, "")
	}
	var first []string
	for run := range 5 {
		mc := newFakeSet(eng)
		r, err := mc.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range r.Metrics {
			got = append(got, m.Labels["container"]+"/"+m.Name)
		}
		if run == 0 {
			first = got
			continue
		}
		if !slices.Equal(got, first) {
			t.Fatalf("run %d order differs:\n%v\n%v", run, got, first)
		}
	}
	if first[0][:1] != "a" || first[len(first)-1][:1] != "f" {
		t.Fatalf("not sorted by container name: %v", first)
	}
	if p := eng.peak.Load(); p != fetchConcurrency {
		t.Fatalf("peak concurrency %d, want %d", p, fetchConcurrency)
	}
}
