package httpcollector

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

func metric(res domain.CollectResult, name string) (domain.Metric, bool) {
	for _, m := range res.Metrics {
		if m.Name == name {
			return m, true
		}
	}
	return domain.Metric{}, false
}

func TestProbe(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(strings.Repeat("x", 200<<10))) // larger than the read limit
	}))
	defer srv.Close()

	ts, err := New(config.Target{Name: "api", Type: config.TypeHTTP, HTTP: &config.HTTPTarget{URL: srv.URL + "/ping"}}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	if len(ts.Collectors) != 1 || ts.Snapshotter != nil {
		t.Fatalf("without actuator: want 1 collector and no snapshotter, got %+v", ts)
	}
	p := ts.Collectors[0].Collector
	if p.Name() != "http:api:liveness" || ts.Collectors[0].Interval != 10*time.Second {
		t.Fatal("liveness naming / interval")
	}
	res, err := p.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Up == nil || !*res.Up {
		t.Fatal("want up")
	}
	if m, _ := metric(res, "http.status"); m.Value != 200 {
		t.Fatalf("status %v", m.Value)
	}
	if _, ok := metric(res, "http.latency_ms"); !ok {
		t.Fatal("latency missing")
	}

	status.Store(http.StatusServiceUnavailable)
	res, err = p.Collect(context.Background())
	if err != nil || res.Up == nil || *res.Up {
		t.Fatalf("503 should be Up=false without error: %v %+v", err, res.Up)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, m := range methods {
		if m != http.MethodGet {
			t.Fatalf("non-GET request %s", m)
		}
	}
}

func TestProbeDownAndSecretsNotInError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close() // connection refused
	ts, err := New(config.Target{Name: "api", HTTP: &config.HTTPTarget{URL: strings.Replace(u, "http://", "http://user:s3cret@", 1) + "/?token=abc"}}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ts.Collectors[0].Collector.Collect(context.Background())
	if err == nil || res.Up == nil || *res.Up {
		t.Fatal("want error and Up=false")
	}
	if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "abc") {
		t.Fatalf("error leaks secrets: %v", err)
	}
}

func TestNewValidation(t *testing.T) {
	bad := []config.Target{
		{Name: "", HTTP: &config.HTTPTarget{URL: "http://x"}},
		{Name: "a"},
		{Name: "a", HTTP: &config.HTTPTarget{URL: "ftp://x"}},
		{Name: "a", HTTP: &config.HTTPTarget{URL: "http://x", ActuatorBase: "nope"}},
	}
	for i, tg := range bad {
		if _, err := New(tg, config.Intervals{}); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
}

type fakeActuator struct {
	mu         sync.Mutex
	uptime     float64
	count      float64
	total      float64
	healthDown bool
	hits       map[string]int
}

func (f *fakeActuator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hits == nil {
		f.hits = map[string]int{}
	}
	f.hits[r.URL.Path]++
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	meter := func(name, unit string, stats map[string]float64) {
		var parts []string
		for k, v := range stats {
			parts = append(parts, fmt.Sprintf(`{"statistic":%q,"value":%v}`, k, v))
		}
		fmt.Fprintf(w, `{"name":%q,"baseUnit":%q,"measurements":[%s],"availableTags":[]}`, name, unit, strings.Join(parts, ","))
	}
	switch r.URL.Path {
	case "/actuator/health":
		if f.healthDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"status":"DOWN","components":{"db":{"status":"DOWN","details":{"error":"password=hunter2"}},"diskSpace":{"status":"UP"}}}`)
			return
		}
		fmt.Fprint(w, `{"status":"UP","components":{"db":{"status":"UP"}}}`)
	case "/actuator/metrics/process.uptime":
		meter("process.uptime", "seconds", map[string]float64{"VALUE": f.uptime})
	case "/actuator/metrics/jvm.memory.used":
		meter("jvm.memory.used", "bytes", map[string]float64{"VALUE": 123456})
	case "/actuator/metrics/jvm.threads.live":
		meter("jvm.threads.live", "threads", map[string]float64{"VALUE": 42})
	case "/actuator/metrics/hikaricp.connections.active":
		meter("hikaricp.connections.active", "", map[string]float64{"VALUE": 10})
	case "/actuator/metrics/hikaricp.connections.pending":
		meter("hikaricp.connections.pending", "", map[string]float64{"VALUE": 3})
	case "/actuator/metrics/hikaricp.connections.max":
		meter("hikaricp.connections.max", "", map[string]float64{"VALUE": 10})
	case "/actuator/metrics/system.cpu.usage":
		meter("system.cpu.usage", "", map[string]float64{"VALUE": 0.25})
	case "/actuator/metrics/http.server.requests":
		meter("http.server.requests", "seconds", map[string]float64{"COUNT": f.count, "TOTAL_TIME": f.total, "MAX": 1.5})
	default: // percentile not enabled
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestActuator(t *testing.T) {
	fa := &fakeActuator{uptime: 100, count: 10, total: 2}
	srv := httptest.NewServer(fa)
	defer srv.Close()
	ts, err := New(config.Target{Name: "terselog", HTTP: &config.HTTPTarget{URL: srv.URL + "/actuator/health", ActuatorBase: srv.URL + "/actuator/"}}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ts.Collectors) != 2 || ts.Snapshotter == nil {
		t.Fatalf("want liveness + actuator + snapshotter, got %+v", ts)
	}
	a := ts.Collectors[1].Collector.(*Actuator)
	clock := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return clock }

	res, err := a.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{
		"actuator.health":              1,
		"process.uptime":               100,
		"jvm.memory.used":              123456,
		"jvm.threads.live":             42,
		"hikaricp.connections.active":  10,
		"hikaricp.connections.pending": 3,
		"hikaricp.connections.max":     10,
		"system.cpu.usage":             0.25,
		"http.server.requests.count":   10,
		"http.server.requests.max_ms":  1500,
	}
	for name, v := range want {
		m, ok := metric(res, name)
		if !ok || m.Value != v {
			t.Errorf("%s = %+v (present %v), want %v", name, m.Value, ok, v)
		}
	}
	if _, ok := metric(res, "http.server.requests.p95_ms"); ok {
		t.Error("p95 should be absent when percentile meter 404s")
	}
	if len(res.Changes) != 0 {
		t.Fatal("no change on first collect")
	}

	// Second tick: avg latency from deltas, uptime reset => restart, 404 meter not re-requested.
	fa.mu.Lock()
	fa.uptime, fa.count, fa.total = 5, 20, 3 // 10 req, 1s => 100ms avg
	fa.mu.Unlock()
	clock = clock.Add(15 * time.Second)
	res, err = a.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := metric(res, "http.server.requests.avg_ms"); m.Value != 100 {
		t.Errorf("avg_ms = %v", m.Value)
	}
	if len(res.Changes) != 1 || res.Changes[0].Kind != domain.ChangeProcessRestart || res.Changes[0].Target != "terselog" {
		t.Fatalf("want process_restart, got %+v", res.Changes)
	}
	fa.mu.Lock()
	if n := fa.hits["/actuator/metrics/http.server.requests.percentile"]; n != 1 {
		t.Errorf("404 meter requested %d times, want 1 (backoff)", n)
	}
	fa.healthDown = true
	fa.mu.Unlock()

	res, _ = a.Collect(context.Background())
	if m, _ := metric(res, "actuator.health"); m.Value != 0 {
		t.Errorf("health DOWN should be 0, got %v", m.Value)
	}
	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Items) != 1 {
		t.Fatalf("items %+v", ev.Items)
	}
	s := ev.Items[0].Summary
	if !strings.Contains(s, "DOWN") || !strings.Contains(s, "db=DOWN") || strings.Contains(s, "hunter2") {
		t.Fatalf("summary %q", s)
	}
	if strings.Index(s, "db=DOWN") > strings.Index(s, "diskSpace=UP") {
		t.Fatalf("non-UP components should come first: %q", s)
	}
}

func TestToMillis(t *testing.T) {
	if toMillis(1, "seconds") != 1000 || toMillis(5, "milliseconds") != 5 || toMillis(2e6, "nanoseconds") != 2 {
		t.Fatal("unit conversion")
	}
}
