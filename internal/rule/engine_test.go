package rule

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var start = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func dur(d time.Duration) config.Duration { return config.Duration(d) }

func res(target string, metrics ...domain.Metric) domain.CollectResult {
	return domain.CollectResult{Target: target, At: start, Metrics: metrics}
}

func m(name string, v float64, labels map[string]string) domain.Metric {
	return domain.Metric{Name: name, Value: v, Labels: labels}
}

func upRes(target string, up bool) domain.CollectResult {
	return domain.CollectResult{Target: target, At: start, Up: &up}
}

// step is one observation at an offset from the previous step.
type step struct {
	advance time.Duration
	result  domain.CollectResult
	want    []domain.AlertState // expected emitted states, in order
}

func TestEngineStateMachine(t *testing.T) {
	cpuRule := config.Rule{Name: "cpu_high", Target: "host", Metric: "cpu.percent", Op: ">", Value: 90, For: dur(time.Minute), Severity: "warning", Kind: config.RuleKindThreshold}
	cpu := func(v float64) domain.CollectResult { return res("host", m("cpu.percent", v, nil)) }
	firing := []domain.AlertState{domain.AlertFiring}
	resolved := []domain.AlertState{domain.AlertResolved}

	tests := []struct {
		name  string
		rules []config.Rule
		steps []step
	}{
		{
			name:  "for duration then dedupe then recovery",
			rules: []config.Rule{cpuRule},
			steps: []step{
				{0, cpu(95), nil},                     // pending
				{30 * time.Second, cpu(96), nil},      // still pending
				{30 * time.Second, cpu(97), firing},   // held 60s -> fire
				{15 * time.Second, cpu(99), nil},      // dedupe
				{15 * time.Second, cpu(99), nil},      // dedupe
				{15 * time.Second, cpu(10), resolved}, // recovery
				{15 * time.Second, cpu(10), nil},      // stays ok
			},
		},
		{
			name:  "flapping within pending resets",
			rules: []config.Rule{cpuRule},
			steps: []step{
				{0, cpu(95), nil},
				{50 * time.Second, cpu(50), nil}, // reset
				{5 * time.Second, cpu(95), nil},  // pending again from here
				{50 * time.Second, cpu(95), nil}, // only 50s
				{10 * time.Second, cpu(95), firing},
			},
		},
		{
			name:  "missing data neither resolves nor resets",
			rules: []config.Rule{cpuRule},
			steps: []step{
				{0, cpu(95), nil},
				{30 * time.Second, res("host", m("mem.percent", 1, nil)), nil}, // no cpu sample
				{30 * time.Second, cpu(95), firing},
				{time.Minute, res("host"), nil}, // empty result: still firing, no resolved
				{time.Minute, cpu(10), resolved},
			},
		},
		{
			name:  "for zero fires immediately",
			rules: []config.Rule{{Name: "r", Target: "host", Metric: "cpu.percent", Op: ">=", Value: 90, Severity: "critical"}},
			steps: []step{
				{0, cpu(90), firing},
				{time.Second, cpu(91), nil},
				{time.Second, cpu(89), resolved},
			},
		},
		{
			name:  "other target ignored",
			rules: []config.Rule{cpuRule},
			steps: []step{
				{0, res("other", m("cpu.percent", 99, nil)), nil},
				{2 * time.Minute, res("other", m("cpu.percent", 99, nil)), nil},
			},
		},
		{
			name:  "liveness up rule",
			rules: []config.Rule{{Name: "db_down", Target: "db", Metric: domain.MetricUp, Op: "==", Value: 0, For: dur(20 * time.Second), Severity: "critical"}},
			steps: []step{
				{0, upRes("db", false), nil},
				{10 * time.Second, upRes("db", false), nil},
				{10 * time.Second, upRes("db", false), firing},
				{10 * time.Second, res("db", m("x", 1, nil)), nil}, // Up nil => no data
				{10 * time.Second, upRes("db", true), resolved},
			},
		},
		{
			name:  "trend rules never fire",
			rules: []config.Rule{{Name: "disk_trend", Target: "host", Metric: "cpu.percent", Op: ">", Value: 0, Kind: config.RuleKindTrend}},
			steps: []step{
				{0, cpu(99), nil},
				{time.Hour, cpu(99), nil},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t: start}
			e := NewEngine(tc.rules, clk.Now)
			for i, s := range tc.steps {
				clk.Advance(s.advance)
				got := e.Observe(s.result)
				if len(got) != len(s.want) {
					t.Fatalf("step %d: got %d events %+v, want %v", i, len(got), got, s.want)
				}
				for j := range got {
					if got[j].State != s.want[j] {
						t.Fatalf("step %d: event %d state %s, want %s", i, j, got[j].State, s.want[j])
					}
				}
			}
		})
	}
}

func TestEngineEventFields(t *testing.T) {
	clk := &fakeClock{t: start}
	rule := config.Rule{Name: "cpu_high", Target: "host", Metric: "cpu.percent", Op: ">", Value: 90, For: dur(time.Minute), Severity: "warning"}
	e := NewEngine([]config.Rule{rule}, clk.Now)
	e.Observe(res("host", m("cpu.percent", 95, nil)))
	clk.Advance(time.Minute)
	ev := e.Observe(res("host", m("cpu.percent", 97.456, nil)))
	if len(ev) != 1 {
		t.Fatalf("events = %+v", ev)
	}
	f := ev[0]
	if f.State != domain.AlertFiring || f.Rule != "cpu_high" || f.Target != "host" || f.Signal != SignalThreshold ||
		f.Metric != "cpu.percent" || f.Value != 97.456 || f.Threshold != 90 || f.Op != ">" || f.Severity != domain.SeverityWarning ||
		!f.Since.Equal(start) || !f.At.Equal(start.Add(time.Minute)) {
		t.Fatalf("firing = %+v", f)
	}
	if !strings.Contains(f.Message, "cpu_high") || !strings.Contains(f.Message, "97.46 > 90") {
		t.Errorf("message = %q", f.Message)
	}
	active := e.ActiveAlerts()
	if len(active) != 1 || active[0].Rule != "cpu_high" || active[0].State != domain.AlertFiring {
		t.Fatalf("active = %+v", active)
	}

	clk.Advance(5 * time.Minute)
	ev = e.Observe(res("host", m("cpu.percent", 20, nil)))
	if len(ev) != 1 {
		t.Fatalf("events = %+v", ev)
	}
	r := ev[0]
	if r.State != domain.AlertResolved || !r.Since.Equal(start.Add(time.Minute)) || !r.At.Equal(start.Add(6*time.Minute)) || r.Value != 20 {
		t.Fatalf("resolved = %+v", r)
	}
	if !strings.Contains(r.Message, "resolved") || !strings.Contains(r.Message, "5m0s") {
		t.Errorf("resolved message = %q", r.Message)
	}
	if len(e.ActiveAlerts()) != 0 {
		t.Error("no active alerts expected after recovery")
	}
}

func TestEngineSignals(t *testing.T) {
	clk := &fakeClock{t: start}
	e := NewEngine([]config.Rule{
		{Name: "down", Target: "*", Metric: domain.MetricUp, Op: "==", Value: 0, Severity: "critical"},
		{Name: "errors", Target: "app", Metric: domain.MetricLogErrors, Op: ">", Value: 5, Severity: "warning"},
		{Name: "mem", Target: "app", Metric: "mem", Op: ">", Value: 1, Severity: "warning"},
	}, clk.Now)
	got := map[string]string{}
	for _, r := range []domain.CollectResult{
		upRes("db", false),
		res("app", m(domain.MetricLogErrors, 10, nil), m("mem", 5, nil)),
	} {
		for _, ev := range e.Observe(r) {
			got[ev.Rule] = ev.Signal
		}
	}
	want := map[string]string{"down": SignalDown, "errors": SignalLogError, "mem": SignalThreshold}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("signal of %s = %q, want %q", k, got[k], v)
		}
	}
}

func TestEngineWildcardAndLabels(t *testing.T) {
	clk := &fakeClock{t: start}
	e := NewEngine([]config.Rule{
		{Name: "disk_full", Target: "*", Metric: "disk.used_percent", Op: ">", Value: 90, For: dur(time.Minute), Severity: "critical"},
	}, clk.Now)
	disk := func(target string, root, data float64) domain.CollectResult {
		return res(target,
			m("disk.used_percent", root, map[string]string{"path": "/"}),
			m("disk.used_percent", data, map[string]string{"path": "/data"}))
	}
	if ev := e.Observe(disk("h1", 95, 50)); len(ev) != 0 {
		t.Fatalf("unexpected %+v", ev)
	}
	if ev := e.Observe(disk("h2", 95, 95)); len(ev) != 0 {
		t.Fatalf("unexpected %+v", ev)
	}
	clk.Advance(time.Minute)
	ev1 := e.Observe(disk("h1", 96, 50))
	ev2 := e.Observe(disk("h2", 96, 96))
	if len(ev1) != 1 || ev1[0].Target != "h1" || !strings.Contains(ev1[0].Message, "{path=/}") {
		t.Fatalf("h1 events = %+v", ev1)
	}
	if len(ev2) != 2 {
		t.Fatalf("h2 events = %+v, want one per label set", ev2)
	}
	if len(e.ActiveAlerts()) != 3 {
		t.Fatalf("active = %+v", e.ActiveAlerts())
	}
	// /data on h2 recovers; / stays firing.
	clk.Advance(15 * time.Second)
	ev := e.Observe(disk("h2", 97, 10))
	if len(ev) != 1 || ev[0].State != domain.AlertResolved || !strings.Contains(ev[0].Message, "{path=/data}") {
		t.Fatalf("recovery = %+v", ev)
	}
	if len(e.ActiveAlerts()) != 2 {
		t.Fatalf("active after recovery = %+v", e.ActiveAlerts())
	}
	// Metric target overrides result target (e.g. docker container mapped to another target).
	e2 := NewEngine([]config.Rule{{Name: "r", Target: "terselog", Metric: "container.restarts", Op: ">", Value: 0, Severity: "warning"}}, clk.Now)
	evs := e2.Observe(domain.CollectResult{Target: "docker", Metrics: []domain.Metric{{Target: "terselog", Name: "container.restarts", Value: 1}}})
	if len(evs) != 1 || evs[0].Target != "terselog" {
		t.Fatalf("mapped target events = %+v", evs)
	}
}

func TestTrendRules(t *testing.T) {
	e := NewEngine([]config.Rule{
		{Name: "a", Metric: "x", Kind: config.RuleKindThreshold},
		{Name: "b", Metric: "disk", Kind: config.RuleKindTrend},
	}, nil)
	tr := e.TrendRules()
	if len(tr) != 1 || tr[0].Name != "b" {
		t.Fatalf("trend rules = %+v", tr)
	}
	tr[0].Name = "mutated"
	if e.TrendRules()[0].Name != "b" {
		t.Fatal("TrendRules must return a copy")
	}
}

func TestEngineConcurrent(t *testing.T) {
	clk := &fakeClock{t: start}
	e := NewEngine([]config.Rule{{Name: "r", Target: "*", Metric: "v", Op: ">", Value: 0, Severity: "warning"}}, clk.Now)
	var wg sync.WaitGroup
	var mu sync.Mutex
	firing := 0
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				n := 0
				for _, ev := range e.Observe(res("t", m("v", 1, nil))) {
					if ev.State == domain.AlertFiring {
						n++
					}
				}
				_ = e.ActiveAlerts()
				clk.Advance(time.Millisecond)
				mu.Lock()
				firing += n
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firing != 1 {
		t.Fatalf("firing events = %d, want exactly 1 (dedupe)", firing)
	}
}

func TestEngineLabelsAreIndependentSeries(t *testing.T) {
	clk := &fakeClock{t: start}
	e := NewEngine([]config.Rule{
		{Name: "disk_full", Target: "host", Metric: "disk.used_percent", Op: ">", Value: 90, Severity: "critical"},
	}, clk.Now)
	root := map[string]string{"path": "/"}
	data := map[string]string{"path": "/data"}
	evs := e.Observe(res("host", m("disk.used_percent", 95, root), m("disk.used_percent", 96, data)))
	if len(evs) != 2 {
		t.Fatalf("events = %+v", evs)
	}
	if evs[0].Labels["path"] == evs[1].Labels["path"] || evs[0].Key() == evs[1].Key() {
		t.Fatalf("label sets must be distinct alerts: %+v", evs)
	}
	for _, ev := range evs {
		if ev.Key() != domain.AlertKey("disk_full", "host", ev.Labels) {
			t.Errorf("key mismatch for %+v", ev)
		}
	}
	act := e.ActiveAlerts()
	if len(act) != 2 || act[0].Labels == nil || act[1].Labels == nil {
		t.Fatalf("active = %+v", act)
	}
	// Only /data recovers; resolved event carries its labels.
	clk.Advance(time.Minute)
	evs = e.Observe(res("host", m("disk.used_percent", 95, root), m("disk.used_percent", 10, data)))
	if len(evs) != 1 || evs[0].State != domain.AlertResolved || evs[0].Labels["path"] != "/data" ||
		evs[0].Key() != domain.AlertKey("disk_full", "host", data) {
		t.Fatalf("resolved = %+v", evs)
	}
	act = e.ActiveAlerts()
	if len(act) != 1 || act[0].Labels["path"] != "/" {
		t.Fatalf("active after recovery = %+v", act)
	}
	// Labels are copies: mutating an event does not affect engine state.
	act[0].Labels["path"] = "mutated"
	if e.ActiveAlerts()[0].Labels["path"] != "/" {
		t.Fatal("engine labels must not alias event labels")
	}
}

func TestEngineDropsStalePendingSeries(t *testing.T) {
	clk := &fakeClock{t: start}
	e := NewEngine([]config.Rule{
		{Name: "r", Target: "*", Metric: "v", Op: ">", Value: 0, For: dur(time.Hour * 24), Severity: "warning"},
		{Name: "f", Target: "*", Metric: "w", Op: ">", Value: 0, Severity: "warning"},
	}, clk.Now)
	for i := 0; i < 50; i++ {
		e.Observe(res("t", m("v", 1, map[string]string{"id": fmt.Sprint(i)})))
	}
	e.Observe(res("t", m("w", 1, nil))) // firing, must survive
	if n := len(e.states); n != 51 {
		t.Fatalf("states = %d, want 51", n)
	}
	clk.Advance(30 * time.Minute)
	// Keep id=0 fresh, and the firing series too (an unobserved firing
	// series of a reporting target is resolved after StaleAfter, see
	// TestEngineResolvesStaleFiringSeries).
	e.Observe(res("t", m("v", 1, map[string]string{"id": "0"}), m("w", 1, nil)))
	clk.Advance(31 * time.Minute)
	e.Observe(res("t")) // triggers sweep
	if n := len(e.states); n != 2 {
		t.Fatalf("states after sweep = %d, want 2 (fresh pending + firing)", n)
	}
	if act := e.ActiveAlerts(); len(act) != 1 || act[0].Rule != "f" {
		t.Fatalf("firing alert must survive sweep: %+v", act)
	}
}

func TestEngineMaxSeries(t *testing.T) {
	clk := &fakeClock{t: start}
	e := NewEngine([]config.Rule{{Name: "r", Target: "*", Metric: "v", Op: ">", Value: 0, For: dur(time.Hour), Severity: "warning"}}, clk.Now)
	var ms []domain.Metric
	for i := 0; i < MaxSeries+100; i++ {
		ms = append(ms, m("v", 1, map[string]string{"id": fmt.Sprint(i)}))
	}
	e.Observe(res("t", ms...))
	if n := len(e.states); n != MaxSeries {
		t.Fatalf("states = %d, want cap %d", n, MaxSeries)
	}
}

func TestRising(t *testing.T) {
	for op, want := range map[string]bool{">": true, ">=": true, "==": true, "": true, "<": false, "<=": false} {
		if got := Rising(config.Rule{Op: op}); got != want {
			t.Errorf("Rising(%q) = %v, want %v", op, got, want)
		}
	}
}

// tlsRule is the example tls_cert_expiring rule: < 14 days, for 0s.
var tlsRule = config.Rule{Name: "tls_cert_expiring", Target: "*", Metric: domain.MetricTLSCertDaysLeft, Op: "<", Value: 14, Severity: "warning"}

func certRes(target, host string, days float64) domain.CollectResult {
	up := true
	r := res(target, m(domain.MetricTLSCertDaysLeft, days, map[string]string{"host": host}))
	r.Up = &up
	return r
}

// A firing series whose label set stops appearing (the redirect moved from
// host b to host c) is resolved after StaleAfter without observations while
// the target keeps reporting, with a "no data" log message; not before.
func TestEngineResolvesStaleFiringSeries(t *testing.T) {
	clk := &fakeClock{t: start}
	e := NewEngine([]config.Rule{tlsRule}, clk.Now)
	if evs := e.Observe(certRes("web", "b.example.com", 10)); len(evs) != 1 || evs[0].State != domain.AlertFiring {
		t.Fatalf("firing = %+v", evs)
	}
	firedAt := clk.Now()
	// Only host c is seen from now on (5-minute cert points, 10s liveness).
	for elapsed := time.Duration(0); elapsed < StaleAfter-time.Minute; {
		clk.Advance(10 * time.Second)
		elapsed += 10 * time.Second
		r := upRes("web", true)
		if elapsed%(5*time.Minute) == 0 {
			r = certRes("web", "c.example.com", 80)
		}
		if evs := e.Observe(r); len(evs) != 0 {
			t.Fatalf("at %v: unexpected %+v", elapsed, evs)
		}
	}
	if act := e.ActiveAlerts(); len(act) != 1 {
		t.Fatalf("still firing before StaleAfter: %+v", act)
	}
	var got []domain.AlertEvent
	for i := 0; i < 20 && len(got) == 0; i++ {
		clk.Advance(10 * time.Second)
		got = e.Observe(upRes("web", true))
	}
	if len(got) != 1 {
		t.Fatalf("stale resolution = %+v, want one event", got)
	}
	ev := got[0]
	if ev.State != domain.AlertResolved || ev.Labels["host"] != "b.example.com" || ev.Target != "web" ||
		!ev.Since.Equal(firedAt) || clk.Now().Sub(firedAt) < StaleAfter || clk.Now().Sub(firedAt) > StaleAfter+2*time.Minute {
		t.Errorf("resolved = %+v (fired %v, now %v)", ev, firedAt, clk.Now())
	}
	if !ev.NoData {
		t.Errorf("NoData = false on a stale resolution")
	}
	if !strings.Contains(ev.Message, "no data") {
		t.Errorf("message = %q, want the no-data reason", ev.Message)
	}
	if act := e.ActiveAlerts(); len(act) != 0 {
		t.Errorf("active after stale resolution = %+v", act)
	}
	// Another target reporting never resolves web's series.
	e2 := NewEngine([]config.Rule{tlsRule}, clk.Now)
	e2.Observe(certRes("web", "b.example.com", 10))
	for i := 0; i < 30; i++ {
		clk.Advance(5 * time.Minute)
		if evs := e2.Observe(certRes("api", "api.example.com", 80)); len(evs) != 0 {
			t.Fatalf("other target resolved web: %+v", evs)
		}
	}
	if len(e2.ActiveAlerts()) != 1 {
		t.Fatal("web series must stay firing without a web result")
	}
}

// A down target's missing data is never recovery: while its latest liveness
// is Up=false (metrics-tier results without the series may still arrive),
// the firing series stays firing however long. When it comes back with a
// renewed certificate, the ordinary resolution (not "no data") happens. The
// down rule itself is never stale-resolved.
func TestEngineStaleFiringKeptWhileTargetDown(t *testing.T) {
	clk := &fakeClock{t: start}
	downRule := config.Rule{Name: "target_down", Target: "*", Metric: domain.MetricUp, Op: "==", Value: 0, Severity: "critical"}
	e := NewEngine([]config.Rule{tlsRule, downRule}, clk.Now)
	e.Observe(certRes("web", "b.example.com", 0.4))
	clk.Advance(10 * time.Second)
	if evs := e.Observe(upRes("web", false)); len(evs) != 1 || evs[0].Rule != "target_down" {
		t.Fatalf("down = %+v", evs)
	}
	for i := 0; i < 200*60; i++ { // 200h
		clk.Advance(time.Minute)
		r := upRes("web", false)
		if i%2 == 1 {
			r = res("web", m("other.metric", 1, nil)) // metrics tier, Up unset
		}
		if evs := e.Observe(r); len(evs) != 0 {
			t.Fatalf("at %d min: missing data treated as recovery: %+v", i, evs)
		}
	}
	if act := e.ActiveAlerts(); len(act) != 2 {
		t.Fatalf("active = %+v, want both still firing", act)
	}
	clk.Advance(10 * time.Second)
	evs := e.Observe(certRes("web", "b.example.com", 80))
	if len(evs) != 2 {
		t.Fatalf("recovery = %+v, want down and cert resolved", evs)
	}
	for _, ev := range evs {
		if ev.State != domain.AlertResolved || strings.Contains(ev.Message, "no data") {
			t.Errorf("recovery event = %+v, want an ordinary resolution", ev)
		}
	}

	// A domain.MetricUp series is never resolved by staleness (only liveness
	// results observe it): a rule firing on up == 1 stays firing while only
	// metrics-tier results arrive.
	upRule := config.Rule{Name: "is_up", Target: "*", Metric: domain.MetricUp, Op: "==", Value: 1, Severity: "warning"}
	e = NewEngine([]config.Rule{upRule}, clk.Now)
	if evs := e.Observe(upRes("db", true)); len(evs) != 1 {
		t.Fatalf("up rule firing = %+v", evs)
	}
	for i := 0; i < 180; i++ {
		clk.Advance(time.Minute)
		if evs := e.Observe(res("db", m("other.metric", 1, nil))); len(evs) != 0 {
			t.Fatalf("up rule resolved by staleness: %+v", evs)
		}
	}
}

func TestTrendWithin(t *testing.T) {
	if got := TrendWithin(config.Rule{}); got != 24*time.Hour {
		t.Errorf("TrendWithin(unset) = %v, want 24h", got)
	}
	r := config.Rule{}
	r.Within = config.Duration(3 * 24 * time.Hour)
	if got := TrendWithin(r); got != 72*time.Hour {
		t.Errorf("TrendWithin(72h) = %v", got)
	}
}
