package docker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// fakeDaemon is an httptest Engine API that fails the test on any non-GET.
type fakeDaemon struct {
	t        testing.TB
	mu       sync.Mutex
	list     []containerSummary
	inspect  map[string]containerInspect
	stats    map[string]containerStats
	nonGET   atomic.Int32
	requests atomic.Int32
	// listQueries records every /containers/json query string.
	listQueries []string
	// filterCache keeps compiled name filters so the fake's own regexp
	// compilation does not show up in the collector benchmarks.
	filterCache map[string][]*regexp.Regexp
}

// filtered returns d.list after the request's name filter; d.mu is held.
func (d *fakeDaemon) filtered(filters string) ([]containerSummary, error) {
	if filters == "" {
		return d.list, nil
	}
	res, ok := d.filterCache[filters]
	if !ok {
		var err error
		if res, err = compileNameFilter(filters); err != nil {
			return nil, err
		}
		if d.filterCache == nil {
			d.filterCache = map[string][]*regexp.Regexp{}
		}
		d.filterCache[filters] = res
	}
	return applyNameFilter(d.list, res), nil
}

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.requests.Add(1)
	if r.Method != http.MethodGet {
		d.nonGET.Add(1)
		d.t.Errorf("non-GET request reached the daemon: %s %s", r.Method, r.URL.Path)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	p := r.URL.Path
	switch {
	case p == "/_ping":
		_, _ = w.Write([]byte("OK"))
	case p == "/containers/json":
		list, err := d.filtered(r.URL.Query().Get("filters"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		d.listQueries = append(d.listQueries, r.URL.RawQuery)
		_ = json.NewEncoder(w).Encode(list)
	case strings.HasSuffix(p, "/json"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/json")
		ins, ok := d.inspect[id]
		if !ok {
			http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(ins)
	case strings.HasSuffix(p, "/stats"):
		if r.URL.Query().Get("stream") != "false" {
			d.t.Errorf("stats must use stream=false: %s", r.URL.RawQuery)
		}
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/stats")
		_ = json.NewEncoder(w).Encode(d.stats[id])
	default:
		http.NotFound(w, r)
	}
}

// compileNameFilter parses an Engine API filters value and compiles its
// "name" expressions (nil when there are none).
func compileNameFilter(filters string) ([]*regexp.Regexp, error) {
	var f map[string][]string
	if err := json.Unmarshal([]byte(filters), &f); err != nil {
		return nil, err
	}
	var res []*regexp.Regexp
	for _, v := range f["name"] {
		re, err := regexp.Compile(v)
		if err != nil {
			return nil, err
		}
		res = append(res, re)
	}
	return res, nil
}

// applyNameFilter keeps the containers the way dockerd does: each name
// expression is a regular expression matched against the container's names
// (which start with "/"); a container is kept if any expression matches any
// name. No expressions keeps everything.
func applyNameFilter(list []containerSummary, res []*regexp.Regexp) []containerSummary {
	if len(res) == 0 {
		return list
	}
	var out []containerSummary
	for _, c := range list {
		if slices.ContainsFunc(c.Names, func(n string) bool {
			return slices.ContainsFunc(res, func(re *regexp.Regexp) bool { return re.MatchString(n) })
		}) {
			out = append(out, c)
		}
	}
	return out
}

func inspectOf(id, name, image, imageID string, restarts int, started string, running bool, health string) containerInspect {
	var ins containerInspect
	ins.ID, ins.Name, ins.Image, ins.RestartCount = id, "/"+name, imageID, restarts
	ins.Config.Image = image
	ins.State.Running = running
	ins.State.Status = map[bool]string{true: "running", false: "exited"}[running]
	ins.State.StartedAt = started
	if health != "" {
		ins.State.Health = &struct {
			Status        string `json:"Status"`
			FailingStreak int    `json:"FailingStreak"`
		}{Status: health}
	}
	return ins
}

func statsOf(total, system uint64, cpus uint32, usage, inactive, limit uint64) containerStats {
	var s containerStats
	s.CPUStats.CPUUsage.TotalUsage, s.CPUStats.SystemUsage, s.CPUStats.OnlineCPUs = total, system, cpus
	s.MemoryStats.Usage, s.MemoryStats.Limit = usage, limit
	s.MemoryStats.Stats = map[string]uint64{"inactive_file": inactive}
	return s
}

func newDaemon(t testing.TB) (*fakeDaemon, *httptest.Server) {
	d := &fakeDaemon{t: t, inspect: map[string]containerInspect{}, stats: map[string]containerStats{}}
	d.list = []containerSummary{{ID: "aaa", Names: []string{"/terselog-app"}}, {ID: "bbb", Names: []string{"/other"}}}
	d.inspect["aaa"] = inspectOf("aaa", "terselog-app", "terselog:v1.4.1", "sha256:1111111111111111", 0, "2026-01-01T00:00:00Z", true, "healthy")
	d.inspect["bbb"] = inspectOf("bbb", "other", "nginx:1", "sha256:2222", 0, "2026-01-01T00:00:00Z", true, "")
	d.stats["aaa"] = statsOf(1_000, 10_000, 2, 600, 100, 1000)
	d.stats["bbb"] = statsOf(1_000, 10_000, 2, 100, 0, 0)
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	return d, srv
}

func target(host string, containers ...string) config.Target {
	return config.Target{Name: "containers", Type: config.TypeDocker, Docker: &config.DockerTarget{
		Host: host, Containers: containers, TargetMap: map[string]string{"terselog-app": "terselog"}}}
}

func metricsFor(ms []domain.Metric, container string) map[string]domain.Metric {
	out := map[string]domain.Metric{}
	for _, m := range ms {
		if m.Labels["container"] == container {
			out[m.Name] = m
		}
	}
	return out
}

func TestGetOnlyTransportRefusesPOST(t *testing.T) {
	d, srv := newDaemon(t)
	hc := newHTTPClient(time.Second)
	for _, m := range []string{http.MethodPost, http.MethodDelete, http.MethodPut, http.MethodHead, http.MethodPatch} {
		req, _ := http.NewRequestWithContext(context.Background(), m, srv.URL+"/containers/aaa/stop", strings.NewReader("{}"))
		resp, err := hc.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, ErrMethodNotAllowed) {
			t.Errorf("%s: expected ErrMethodNotAllowed, got %v", m, err)
		}
	}
	if d.requests.Load() != 0 {
		t.Fatalf("refused requests reached the server: %d", d.requests.Load())
	}
	resp, err := hc.Get(srv.URL + "/_ping")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if d.requests.Load() != 1 {
		t.Fatal("GET did not reach the server")
	}
}

func TestBaseURL(t *testing.T) {
	cases := map[string]string{
		"tcp://127.0.0.1:2375":       "http://127.0.0.1:2375",
		"http://proxy:2375/":         "http://proxy:2375",
		"https://user:pw@proxy:2376": "https://proxy:2376",
	}
	for in, want := range cases {
		got, err := baseURL(in)
		if err != nil || got != want {
			t.Errorf("%s => %s, %v", in, got, err)
		}
	}
	for _, bad := range []string{"unix:///var/run/docker.sock", "npipe:////./pipe/docker_engine", "", "127.0.0.1:2375"} {
		if _, err := baseURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMetricsChangesAndMapping(t *testing.T) {
	d, srv := newDaemon(t)
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	ts, err := New(target(srv.URL, "terselog-app", "gone"), config.Intervals{}, nil, withClock(clk.now), WithLogger(discard()))
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	mc := ts.Collectors[1].Collector
	if mc.Name() != "docker:containers:metrics" {
		t.Fatalf("name %s", mc.Name())
	}
	r, err := mc.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.Target != "containers" || len(r.Changes) != 0 {
		t.Fatalf("first tick: %+v", r)
	}
	m := metricsFor(r.Metrics, "terselog-app")
	if m["docker.up"].Target != "terselog" || m["docker.up"].Value != 1 || m["docker.healthy"].Value != 1 {
		t.Fatalf("mapping/state: %+v", m)
	}
	if m["docker.mem_usage_bytes"].Value != 500 || m["docker.mem_percent"].Value != 50 {
		t.Fatalf("memory: %+v", m)
	}
	if _, ok := m["docker.cpu_percent"]; ok {
		t.Fatal("cpu needs two samples")
	}
	if len(metricsFor(r.Metrics, "other")) != 0 {
		t.Fatal("unwatched container collected")
	}
	if g := metricsFor(r.Metrics, "gone"); g["docker.up"].Value != 0 || g["docker.present"].Value != 0 || g["docker.up"].Target != "containers" {
		t.Fatalf("missing container: %+v", g)
	}
	assertIdentityLabels(t, r.Metrics)

	// Tick 2: CPU moved, container restarted in place (restart count + StartedAt).
	clk.t = clk.t.Add(15 * time.Second)
	d.mu.Lock()
	d.stats["aaa"] = statsOf(1_500, 12_000, 2, 600, 100, 1000)
	d.inspect["aaa"] = inspectOf("aaa", "terselog-app", "terselog:v1.4.1", "sha256:1111111111111111", 1, "2026-01-01T00:00:10Z", true, "unhealthy")
	d.mu.Unlock()
	r, _ = mc.Collect(context.Background())
	m = metricsFor(r.Metrics, "terselog-app")
	if m["docker.cpu_percent"].Value != 50 { // 500/2000*2*100
		t.Fatalf("cpu: %+v", m["docker.cpu_percent"])
	}
	if m["docker.healthy"].Value != 0 {
		t.Fatal("unhealthy not reported")
	}
	if len(r.Changes) != 1 || r.Changes[0].Kind != domain.ChangeContainerRestart || r.Changes[0].Target != "terselog" ||
		r.Changes[0].Detail["restart_count"] != "1" {
		t.Fatalf("restart: %+v", r.Changes)
	}

	// Tick 3: nothing changed => no duplicate event.
	clk.t = clk.t.Add(15 * time.Second)
	r, _ = mc.Collect(context.Background())
	if len(r.Changes) != 0 {
		t.Fatalf("duplicate: %+v", r.Changes)
	}

	// Tick 4: redeploy with a new image (container recreated).
	clk.t = clk.t.Add(15 * time.Second)
	d.mu.Lock()
	d.list[0].ID = "ccc"
	d.inspect["ccc"] = inspectOf("ccc", "terselog-app", "terselog:v1.4.2", "sha256:3333333333333333", 0, "2026-01-01T00:01:00Z", true, "starting")
	d.stats["ccc"] = statsOf(10, 20_000, 2, 300, 0, 1000)
	d.mu.Unlock()
	r, _ = mc.Collect(context.Background())
	if len(r.Changes) != 1 || r.Changes[0].Kind != domain.ChangeImageChange {
		t.Fatalf("image change: %+v", r.Changes)
	}
	det := r.Changes[0].Detail
	if det["old_image"] != "terselog:v1.4.1" || det["new_image"] != "terselog:v1.4.2" || det["new_image_id"] != "333333333333" {
		t.Fatalf("detail: %v", det)
	}
	if _, ok := metricsFor(r.Metrics, "terselog-app")["docker.cpu_percent"]; ok {
		t.Fatal("cpu across different container IDs must be skipped")
	}
	if d.nonGET.Load() != 0 {
		t.Fatal("non-GET reached daemon")
	}
}

// Regression (verify A/D4): a container not in target_map belongs to the
// docker target itself, not to a target named after the container, so its
// restarts and image changes reach the incident change context of a
// configured target. The container name stays in Detail and labels.
func TestUnmappedContainerAttributedToDockerTarget(t *testing.T) {
	d, srv := newDaemon(t)
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	ts, err := New(target(srv.URL, "other"), config.Intervals{}, nil, withClock(clk.now), WithLogger(discard()))
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	mc := ts.Collectors[1].Collector
	r, err := mc.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := metricsFor(r.Metrics, "other")
	if len(m) == 0 {
		t.Fatal("no metrics for container other")
	}
	for name, mt := range m {
		if mt.Target != "containers" || mt.Labels["container"] != "other" {
			t.Fatalf("%s: target %q labels %v, want target containers + container label", name, mt.Target, mt.Labels)
		}
	}

	clk.t = clk.t.Add(15 * time.Second)
	d.mu.Lock()
	d.inspect["bbb"] = inspectOf("bbb", "other", "nginx:1", "sha256:2222", 1, "2026-01-01T00:00:10Z", true, "")
	d.mu.Unlock()
	r, _ = mc.Collect(context.Background())
	if len(r.Changes) != 1 || r.Changes[0].Kind != domain.ChangeContainerRestart ||
		r.Changes[0].Target != "containers" || r.Changes[0].Detail["container"] != "other" {
		t.Fatalf("restart: %+v", r.Changes)
	}

	clk.t = clk.t.Add(15 * time.Second)
	d.mu.Lock()
	d.inspect["bbb"] = inspectOf("bbb", "other", "nginx:2", "sha256:4444", 1, "2026-01-01T00:00:10Z", true, "")
	d.mu.Unlock()
	r, _ = mc.Collect(context.Background())
	if len(r.Changes) != 1 || r.Changes[0].Kind != domain.ChangeImageChange ||
		r.Changes[0].Target != "containers" || r.Changes[0].Detail["container"] != "other" {
		t.Fatalf("image change: %+v", r.Changes)
	}

	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range ev.Items {
		if it.Target != "containers" {
			t.Fatalf("evidence target %q, want containers: %+v", it.Target, it)
		}
	}
}

func TestDetectChangesPure(t *testing.T) {
	at := time.Now()
	base := containerState{id: "a", imageID: "sha256:1", imageRef: "app:1", restartCount: 2, startedAt: "2026-01-01T00:00:00Z"}
	var ins containerInspect
	if ev := detectChanges("t", "c", base, base, ins, at); len(ev) != 0 {
		t.Fatalf("no change expected: %v", ev)
	}
	cur := base
	cur.startedAt = "2026-01-02T00:00:00Z"
	ins.State.OOMKilled = true
	ev := detectChanges("t", "c", base, cur, ins, at)
	if len(ev) != 1 || ev[0].Kind != domain.ChangeContainerRestart || ev[0].Detail["oom_killed"] != "true" {
		t.Fatalf("startedAt change: %v", ev)
	}
	cur = base
	cur.imageID = "sha256:2"
	if ev := detectChanges("t", "c", base, cur, ins, at); len(ev) != 1 || ev[0].Kind != domain.ChangeImageChange {
		t.Fatalf("image id change: %v", ev)
	}
	cur = base
	cur.startedAt = "0001-01-01T00:00:00Z" // stopped & never started again
	if ev := detectChanges("t", "c", base, cur, ins, at); len(ev) != 0 {
		t.Fatalf("zero StartedAt must not be a restart: %v", ev)
	}
}

func TestLivenessAndSnapshot(t *testing.T) {
	d, srv := newDaemon(t)
	d.inspect["aaa"] = inspectOf("aaa", "terselog-app", "terselog:v1.4.2", "sha256:1111111111111111", 3, "2026-01-01T00:00:00Z", false, "unhealthy")
	ts, err := New(target("tcp://"+strings.TrimPrefix(srv.URL, "http://")), config.Intervals{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ts.Collectors[0].Collector.Collect(context.Background())
	if err != nil || r.Up == nil || !*r.Up {
		t.Fatalf("liveness: %+v %v", r, err)
	}
	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Items) != 2 {
		t.Fatalf("items: %+v", ev.Items)
	}
	first := ev.Items[0]
	if first.Target != "terselog" || !strings.Contains(first.Summary, "state=exited health=unhealthy restarts=3") ||
		first.Kind != domain.EvidenceContainer || first.Priority != domain.PriorityLockOrQ {
		t.Fatalf("unhealthy container must come first: %+v", first)
	}
	srv.Close()
	r, err = ts.Collectors[0].Collector.Collect(context.Background())
	if err != nil || *r.Up {
		t.Fatalf("down: %+v %v", r, err)
	}
}

func TestNewRejectsRawSocket(t *testing.T) {
	if _, err := New(target("unix:///var/run/docker.sock"), config.Intervals{}, nil); err == nil {
		t.Fatal("raw socket accepted")
	}
}

// assertIdentityLabels: metrics carry only the stable container label.
func assertIdentityLabels(t *testing.T, ms []domain.Metric) {
	t.Helper()
	for _, m := range ms {
		if len(m.Labels) != 1 || m.Labels["container"] == "" {
			t.Errorf("metric %s has non-identity labels: %v", m.Name, m.Labels)
		}
	}
}

func TestLabelsStableAcrossStateChange(t *testing.T) {
	d, srv := newDaemon(t)
	ts, err := New(target(srv.URL, "terselog-app"), config.Intervals{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mc := ts.Collectors[1].Collector
	r1, _ := mc.Collect(context.Background())
	d.mu.Lock()
	d.inspect["aaa"] = inspectOf("aaa", "terselog-app", "terselog:v1.4.1", "sha256:1111111111111111", 1, "2026-01-01T00:05:00Z", false, "unhealthy")
	d.mu.Unlock()
	r2, _ := mc.Collect(context.Background())
	assertIdentityLabels(t, r1.Metrics)
	assertIdentityLabels(t, r2.Metrics)
	up1, up2 := metricsFor(r1.Metrics, "terselog-app")["docker.up"], metricsFor(r2.Metrics, "terselog-app")["docker.up"]
	if up1.Value != 1 || up2.Value != 0 || len(up1.Labels) != len(up2.Labels) || up1.Labels["container"] != up2.Labels["container"] {
		t.Fatalf("docker.up must be one series: %+v / %+v", up1, up2)
	}
	if h := metricsFor(r2.Metrics, "terselog-app")["docker.healthy"]; h.Value != 0 {
		t.Fatalf("healthy: %+v", h)
	}
}

// fakeEngine is an in-memory engine; onInspect can cancel the ctx mid-loop.
type fakeEngine struct {
	list      []containerSummary
	inspect   map[string]containerInspect
	onInspect func(id string)
}

func (f *fakeEngine) Ping(context.Context) error { return nil }
func (f *fakeEngine) ListContainers(context.Context, []string) ([]containerSummary, error) {
	return append([]containerSummary(nil), f.list...), nil
}
func (f *fakeEngine) Inspect(ctx context.Context, id string) (containerInspect, error) {
	if f.onInspect != nil {
		f.onInspect(id)
	}
	if err := ctx.Err(); err != nil {
		return containerInspect{}, err
	}
	return f.inspect[id], nil
}
func (f *fakeEngine) Stats(ctx context.Context, id string) (containerStats, error) {
	if err := ctx.Err(); err != nil {
		return containerStats{}, err
	}
	return statsOf(1, 1, 1, 1, 0, 0), nil
}

func newFakeSet(eng engine) domain.Collector {
	tg := target("tcp://unused:1")
	return newTargetSet(tg, eng, config.Intervals{}, options{log: discard(), now: time.Now}).Collectors[1].Collector
}

func TestPartialLoopKeepsState(t *testing.T) {
	eng := &fakeEngine{
		list: []containerSummary{{ID: "a", Names: []string{"/a"}}, {ID: "b", Names: []string{"/b"}}},
		inspect: map[string]containerInspect{
			"a": inspectOf("a", "a", "app:1", "sha256:a1", 0, "2026-01-01T00:00:00Z", true, ""),
			"b": inspectOf("b", "b", "app:1", "sha256:b1", 0, "2026-01-01T00:00:00Z", true, ""),
		},
	}
	mc := newFakeSet(eng)
	if _, err := mc.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Tick 2: "b" changed image but the ctx expires right after inspecting
	// "a". Containers are fetched two at a time, so "b" may or may not have
	// been inspected before the cancel; either way its image change must be
	// reported exactly once over ticks 2 and 3.
	eng.inspect["b"] = inspectOf("b", "b", "app:2", "sha256:b2", 0, "2026-01-01T00:10:00Z", true, "")
	ctx, cancel := context.WithCancel(context.Background())
	eng.onInspect = func(id string) {
		if id == "a" {
			defer cancel()
		}
	}
	r, _ := mc.Collect(ctx)
	changes := r.Changes
	// Tick 3 completes: if b was not reached, its previous state survived,
	// so the image change is reported now.
	eng.onInspect = nil
	r, err := mc.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	changes = append(changes, r.Changes...)
	if len(changes) != 1 || changes[0].Kind != domain.ChangeImageChange || changes[0].Detail["container"] != "b" {
		t.Fatalf("image change lost or duplicated after partial tick: %+v", changes)
	}
}

// With b's inspect forced to happen after the cancel, b is not reached in
// tick 2 and its change surfaces in tick 3 (the sequential guarantee).
func TestPartialLoopUnreachedContainerKeepsState(t *testing.T) {
	eng := &fakeEngine{
		list: []containerSummary{{ID: "a", Names: []string{"/a"}}, {ID: "b", Names: []string{"/b"}}},
		inspect: map[string]containerInspect{
			"a": inspectOf("a", "a", "app:1", "sha256:a1", 0, "2026-01-01T00:00:00Z", true, ""),
			"b": inspectOf("b", "b", "app:1", "sha256:b1", 0, "2026-01-01T00:00:00Z", true, ""),
		},
	}
	mc := newFakeSet(eng)
	if _, err := mc.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	eng.inspect["b"] = inspectOf("b", "b", "app:2", "sha256:b2", 0, "2026-01-01T00:10:00Z", true, "")
	ctx, cancel := context.WithCancel(context.Background())
	eng.onInspect = func(id string) {
		if id == "a" {
			cancel()
			return
		}
		<-ctx.Done() // b never completes before the cancel
	}
	if r, _ := mc.Collect(ctx); len(r.Changes) != 0 {
		t.Fatalf("b was not reached: %+v", r.Changes)
	}
	eng.onInspect = nil
	r, err := mc.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Changes) != 1 || r.Changes[0].Kind != domain.ChangeImageChange || r.Changes[0].Detail["container"] != "b" {
		t.Fatalf("image change lost after partial tick: %+v", r.Changes)
	}
}

func TestDownUpDeployReportsImageChange(t *testing.T) {
	full := []containerSummary{{ID: "a", Names: []string{"/a"}}}
	eng := &fakeEngine{list: full, inspect: map[string]containerInspect{
		"a": inspectOf("a", "a", "app:1", "sha256:a1", 0, "2026-01-01T00:00:00Z", true, ""),
	}}
	mc := newFakeSet(eng)
	_, _ = mc.Collect(context.Background())
	// compose down: absent for 3 ticks.
	eng.list = nil
	for i := 0; i < 3; i++ {
		if r, _ := mc.Collect(context.Background()); len(r.Changes) != 0 {
			t.Fatalf("absent tick change: %+v", r.Changes)
		}
	}
	// compose up with a new image and a new container ID.
	eng.list = []containerSummary{{ID: "c", Names: []string{"/a"}}}
	eng.inspect["c"] = inspectOf("c", "a", "app:2", "sha256:a2", 0, "2026-01-01T00:02:00Z", true, "")
	r, _ := mc.Collect(context.Background())
	if len(r.Changes) != 1 || r.Changes[0].Kind != domain.ChangeImageChange || r.Changes[0].Detail["new_image"] != "app:2" {
		t.Fatalf("down/up deploy: %+v", r.Changes)
	}

	// Absent longer than absentKeepTicks: state is forgotten (first observation, no event).
	eng.list = nil
	for i := 0; i <= absentKeepTicks; i++ {
		_, _ = mc.Collect(context.Background())
	}
	eng.list = []containerSummary{{ID: "d", Names: []string{"/a"}}}
	eng.inspect["d"] = inspectOf("d", "a", "app:3", "sha256:a3", 0, "2026-01-01T01:00:00Z", true, "")
	if r, _ := mc.Collect(context.Background()); len(r.Changes) != 0 {
		t.Fatalf("state should have expired: %+v", r.Changes)
	}
	if n := len(mc.(*metricsCollector).absent); n != 0 {
		t.Fatalf("absent map leaks: %d", n)
	}
}

// A crash loop shows in docker.restart_streak although the container is
// running at every sample; it holds while the loop goes on, falls back to 0
// after 10 quiet minutes, and a redeploy is not a restart.
func TestRestartStreak(t *testing.T) {
	d, srv := newDaemon(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := &clock{t: start}
	ts, err := New(target(srv.URL, "terselog-app"), config.Intervals{}, nil, withClock(clk.now), WithLogger(discard()))
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	step := func(after time.Duration, id string, count int, startedAt string, want float64) {
		t.Helper()
		clk.t = start.Add(after)
		d.mu.Lock()
		d.list[0].ID = id
		d.inspect[id] = inspectOf(id, "terselog-app", "terselog:v1.4.1", "sha256:1111111111111111", count, startedAt, true, "healthy")
		d.stats[id] = statsOf(1_500, 12_000, 2, 600, 100, 1000)
		d.mu.Unlock()
		r, err := ts.Collectors[1].Collector.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		m, ok := metricsFor(r.Metrics, "terselog-app")["docker.restart_streak"]
		if !ok || m.Value != want || m.Target != "terselog" {
			t.Fatalf("at +%v: %+v, want %v", after, m, want)
		}
	}
	step(0, "aaa", 7, "2026-01-01T00:00:00Z", 0) // restarts before TerseWatch started
	step(1*time.Minute, "aaa", 8, "s1", 1)
	step(2*time.Minute, "aaa", 10, "s2", 3) // two within one tick
	step(3*time.Minute, "aaa", 10, "s3", 4) // docker restart: only StartedAt moves
	step(7*time.Minute, "aaa", 11, "s4", 5)
	step(12*time.Minute, "aaa", 12, "s5", 6) // a slow loop must not drop below a threshold
	step(17*time.Minute, "aaa", 13, "s6", 7)
	step(18*time.Minute, "bbb", 0, "s7", 7) // recreated by a deploy
	step(26*time.Minute+59*time.Second, "bbb", 0, "s7", 7)
	step(27*time.Minute, "bbb", 0, "s7", 0)
	step(60*time.Minute, "bbb", 5, "s8", 1) // not observed for a while: spacing unknown
}
