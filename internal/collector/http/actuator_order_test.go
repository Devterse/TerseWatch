package httpcollector

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
)

// Pins the exact metric sequence (name, unit, value) of two actuator ticks,
// including p95 and the restart change, as produced before the table-driven
// rewrite of Collect.
func TestActuatorMetricSequence(t *testing.T) {
	fa := &fakeActuator{uptime: 100, count: 10, total: 2}
	mux := http.NewServeMux()
	mux.HandleFunc("/actuator/metrics/http.server.requests.percentile", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "tag=phi:0.95" {
			t.Errorf("p95 query %q", r.URL.RawQuery)
		}
		fmt.Fprint(w, `{"name":"http.server.requests.percentile","baseUnit":"seconds","measurements":[{"statistic":"VALUE","value":0.25}]}`)
	})
	mux.Handle("/", fa)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ts, err := New(config.Target{Name: "terselog", HTTP: &config.HTTPTarget{URL: srv.URL + "/actuator/health", ActuatorBase: srv.URL + "/actuator"}}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	a := ts.Collectors[1].Collector.(*Actuator)
	a.now = func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) }

	seq := func() []string {
		t.Helper()
		res, err := a.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range res.Metrics {
			out = append(out, fmt.Sprintf("%s|%s|%g", m.Name, m.Unit, m.Value))
		}
		for _, c := range res.Changes {
			out = append(out, fmt.Sprintf("change %s %v", c.Kind, c.Detail))
		}
		return out
	}
	base := []string{
		"actuator.health||1",
		"process.uptime|s|%g",
		"jvm.memory.used|bytes|123456",
		"jvm.threads.live|count|42",
		"hikaricp.connections.active|count|10",
		"hikaricp.connections.pending|count|3",
		"hikaricp.connections.max|count|10",
		"system.cpu.usage|ratio|0.25",
		"http.server.requests.count|count|%g",
		"http.server.requests.max_ms|ms|1500",
	}
	want1 := slices.Clone(base)
	want1[1], want1[8] = fmt.Sprintf(want1[1], 100.0), fmt.Sprintf(want1[8], 10.0)
	want1 = append(want1, "http.server.requests.p95_ms|ms|250")
	if got := seq(); !slices.Equal(got, want1) {
		t.Fatalf("tick 1:\n got %q\nwant %q", got, want1)
	}

	fa.mu.Lock()
	fa.uptime, fa.count, fa.total = 5, 20, 3 // restart; 10 requests took 1s
	fa.mu.Unlock()
	want2 := slices.Clone(base)
	want2[1], want2[8] = fmt.Sprintf(want2[1], 5.0), fmt.Sprintf(want2[8], 20.0)
	want2 = append(want2, "http.server.requests.avg_ms|ms|100", "http.server.requests.p95_ms|ms|250",
		"change process_restart map[new_uptime_secs:5 old_uptime_secs:100 what:jvm_process]")
	if got := seq(); !slices.Equal(got, want2) {
		t.Fatalf("tick 2:\n got %q\nwant %q", got, want2)
	}
}
