package incident

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// countingSnap counts Snapshot calls.
type countingSnap struct {
	n     atomic.Int32
	items []domain.EvidenceItem
}

func (c *countingSnap) Snapshot(context.Context) (domain.Evidence, error) {
	c.n.Add(1)
	return domain.Evidence{Items: c.items}, nil
}

func metricFire(target, rule, metric string, v float64) domain.AlertEvent {
	return domain.AlertEvent{State: domain.AlertFiring, Rule: rule, Target: target, Signal: "threshold", Metric: metric,
		Value: v, Threshold: 1, Op: ">", Severity: domain.SeverityCritical, Since: t0, At: t0}
}

func seedRootImpact(s *memStore) {
	s.changes = []domain.ChangeEvent{{
		Target: "terselog", Kind: domain.ChangeImageChange, At: t0.Add(-2 * time.Hour),
		Detail: map[string]string{"old_image": "repo/terselog:v1.4.1", "new_image": "repo/terselog:v1.4.2"},
	}}
	lw := 0.2
	s.baselines["terselog|http.p95"] = domain.Baseline{Current: 1.8, LastWeek: &lw, Unit: "s"}
}

func hasEvidence(ic domain.IncidentContext, kind domain.EvidenceKind, target, sub string) bool {
	for _, e := range ic.Evidence {
		if e.Kind == kind && e.Target == target && strings.Contains(e.Summary, sub) {
			return true
		}
	}
	return false
}

// Regression (verify C defect 1): main-db fires first, terselog attaches
// later. The context must be rebuilt with terselog's recent change, its
// firing-metric baseline and its rule/snapshot evidence; the message is
// edited and the AI analysis re-run on the new context.
func TestRootThenImpactRebuildsContext(t *testing.T) {
	dbSnap := &countingSnap{items: []domain.EvidenceItem{{Kind: domain.EvidenceLock, Summary: "lock wait trx 1 on orders"}}}
	appSnap := &countingSnap{items: []domain.EvidenceItem{{Kind: domain.EvidenceContainer, Summary: "terselog pool active 20/20"}}}
	e := newEnv(t, func(d *Deps) {
		d.Snapshotters = map[string]domain.Snapshotter{"main-db": dbSnap, "terselog": appSnap}
	})
	seedRootImpact(e.store)

	mustHandle(t, e.m, metricFire("main-db", "db_threads", "threads_running", 80))
	mustHandle(t, e.m, metricFire("terselog", "http_p95", "http.p95", 1.8))

	if n := len(e.tg.Sends()); n != 1 {
		t.Fatalf("sends = %d, want 1", n)
	}
	edits := e.tg.Edits()
	if len(edits) == 0 {
		t.Fatal("no edits")
	}
	last := edits[len(edits)-1].Msg.Text
	for _, want := range []string{"root cause: main-db / impact: terselog", "2h 전 terselog 이미지 v1.4.1→v1.4.2", "p95 1.8s, 평소 0.2s", "🤖 AI 분석"} {
		if !strings.Contains(last, want) {
			t.Errorf("final message missing %q:\n%s", want, last)
		}
	}
	if strings.Contains(last, "수집 중") {
		t.Errorf("final message still provisional:\n%s", last)
	}

	ic, ok := e.store.Context(1)
	if !ok {
		t.Fatal("context not saved")
	}
	if len(ic.Changes) != 1 || len(ic.Baselines) != 1 || ic.Baselines[0].Target != "terselog" {
		t.Errorf("stored context changes=%v baselines=%v", ic.Changes, ic.Baselines)
	}
	if len(ic.Incident.Impacted) != 1 || ic.Incident.Impacted[0] != "terselog" {
		t.Errorf("stored context incident impacted = %v", ic.Incident.Impacted)
	}
	for _, c := range []struct {
		kind           domain.EvidenceKind
		target, substr string
	}{
		{domain.EvidenceRule, "terselog", "http.p95"},
		{domain.EvidenceRule, "main-db", "threads_running"},
		{domain.EvidenceChange, "terselog", "v1.4.2"},
		{domain.EvidenceBaseline, "terselog", "평소 0.2s"},
		{domain.EvidenceContainer, "terselog", "pool active"},
		{domain.EvidenceLock, "main-db", "lock wait"},
	} {
		if !hasEvidence(ic, c.kind, c.target, c.substr) {
			t.Errorf("stored context lacks %s/%s %q: %+v", c.kind, c.target, c.substr, ic.Evidence)
		}
	}
	// The detection-time snapshot of main-db is reused, not taken again.
	if n := dbSnap.n.Load(); n != 1 {
		t.Errorf("main-db snapshots = %d, want 1 (reused on rebuild)", n)
	}
	if n := appSnap.n.Load(); n != 1 {
		t.Errorf("terselog snapshots = %d, want 1", n)
	}

	calls := e.ai.Calls()
	if len(calls) == 0 {
		t.Fatal("no AI analysis")
	}
	ai := calls[len(calls)-1]
	if len(ai.Incident.Impacted) != 1 || len(ai.Changes) != 1 || !hasEvidence(ai, domain.EvidenceChange, "terselog", "v1.4.2") {
		t.Errorf("last AI input lacks terselog: impacted=%v changes=%v", ai.Incident.Impacted, ai.Changes)
	}
}

// Several targets attaching within AttachCoalesce cost one rebuild.
func TestAttachBurstCoalescedIntoOneRebuild(t *testing.T) {
	dbSnap := &countingSnap{}
	e := newEnv(t, func(d *Deps) {
		d.Analyzer = nil
		d.AttachCoalesce = 100 * time.Millisecond
		d.Snapshotters = map[string]domain.Snapshotter{"main-db": dbSnap}
	})
	seedRootImpact(e.store)
	mustHandle(t, e.m, metricFire("main-db", "db_threads", "threads_running", 80))
	saves := e.store.SaveCount()

	start := time.Now()
	for _, tgt := range []string{"terselog", "admin", "terselog-log"} {
		if err := e.m.Handle(context.Background(), metricFire(tgt, "r", "x", 2)); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Errorf("attach must not block the caller (%s)", d)
	}
	e.m.Wait()
	if got := e.store.SaveCount() - saves; got != 1 {
		t.Errorf("context saves after burst = %d, want 1 (coalesced)", got)
	}
	ic, _ := e.store.Context(1)
	if len(ic.Incident.Impacted) != 3 || len(ic.Changes) != 1 {
		t.Errorf("rebuilt context impacted=%v changes=%d", ic.Incident.Impacted, len(ic.Changes))
	}
	if n := dbSnap.n.Load(); n != 1 {
		t.Errorf("main-db snapshots = %d, want 1", n)
	}
	if len(e.tg.Sends()) != 1 {
		t.Errorf("sends = %d, want 1", len(e.tg.Sends()))
	}
}

// Ground rule 3 / task 2: the firing alert's labels select the exact series
// for its baseline; root-cause key metrics get one baseline per series
// (capped) instead of a merged one.
func TestBaselinesUseSeriesLabels(t *testing.T) {
	e := newEnv(t, nil)
	s := e.store
	s.latest["main-db"] = []domain.Metric{
		{Name: "disk.used_percent", Labels: map[string]string{"path": "/"}},
		{Name: "disk.used_percent", Labels: map[string]string{"path": "/data"}},
		{Name: "mysql.threads_running"},
	}
	s.labelSets["main-db|disk.used_percent"] = []map[string]string{{"path": "/"}, {"path": "/data"}, {"path": "/x"}, {"path": "/y"}}
	s.baselines["main-db|disk.used_percent|{path=/data}"] = domain.Baseline{Current: 97}
	s.baselines["main-db|disk.used_percent|{path=/}"] = domain.Baseline{Current: 40}
	s.baselines["main-db|disk.used_percent|{path=/x}"] = domain.Baseline{Current: 10}
	s.baselines["main-db|mysql.threads_running"] = domain.Baseline{Current: 5}

	alert := metricFire("main-db", "disk_full", "disk.used_percent", 97)
	alert.Labels = map[string]string{"path": "/data"}
	ic, err := e.m.BuildContext(context.Background(), domain.Incident{ID: 1, RootCause: "main-db", Alerts: []domain.AlertEvent{alert}})
	if err != nil {
		t.Fatal(err)
	}
	calls := s.BaselineCalls()
	want := []string{
		"main-db|disk.used_percent|{path=/data}", // firing series first
		"main-db|disk.used_percent|{path=/}",
		"main-db|disk.used_percent|{path=/x}", // cap: 3 series (path=/data already done)
		"main-db|mysql.threads_running|",
	}
	if strings.Join(calls, " ") != strings.Join(want, " ") {
		t.Errorf("baseline calls = %v, want %v", calls, want)
	}
	if len(ic.Baselines) != 4 || ic.Baselines[0].Labels["path"] != "/data" || ic.Baselines[0].Current != 97 {
		t.Errorf("baselines = %+v", ic.Baselines)
	}
}

// fakeClock is a settable clock plus a controllable After.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	fire   chan time.Time
	waited []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{now: t0, fire: make(chan time.Time, 1)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waited = append(c.waited, d)
	return c.fire
}

func (c *fakeClock) Waited() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waited...)
}

func seedWindowSeries(s *memStore) {
	s.series["main-db|threads_running"] = []domain.MetricPoint{
		{At: t0.Add(-5 * time.Minute), Value: 10},
		{At: t0, Value: 80},
		{At: t0.Add(2 * time.Minute), Value: 85},
		{At: t0.Add(5 * time.Minute), Value: 90},
		{At: t0.Add(12 * time.Minute), Value: 5},
	}
}

func postItem(ic domain.IncidentContext) (domain.EvidenceItem, bool) {
	for _, e := range ic.Evidence {
		if e.Kind == domain.EvidenceMetric && strings.Contains(e.Summary, "탐지 후") {
			return e, true
		}
	}
	return domain.EvidenceItem{}, false
}

// Task 3: MetricWindow after detection the post-detection window is appended
// to the stored context (new ID after the existing ones), without sending a
// message.
func TestPostDetectionWindowAfterMetricWindow(t *testing.T) {
	clk := newFakeClock()
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil; d.Now = clk.Now; d.After = clk.After })
	seedWindowSeries(e.store)
	mustHandle(t, e.m, metricFire("main-db", "db_threads", "threads_running", 80))

	if w := clk.Waited(); len(w) != 1 || w[0] != 10*time.Minute {
		t.Fatalf("post window timer = %v, want [10m]", w)
	}
	ic, _ := e.store.Context(1)
	if _, ok := postItem(ic); ok {
		t.Fatal("post window captured before it elapsed")
	}
	pre := len(ic.Evidence)
	sends, edits := len(e.tg.Sends()), len(e.tg.Edits())
	saves := e.store.SaveCount()

	clk.Set(t0.Add(10 * time.Minute))
	clk.fire <- clk.Now()
	deadline := time.Now().Add(2 * time.Second)
	for e.store.SaveCount() == saves && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	e.m.Wait()
	ic, _ = e.store.Context(1)
	it, ok := postItem(ic)
	if !ok {
		t.Fatalf("post window not stored: %+v", ic.Evidence)
	}
	if !strings.Contains(it.Summary, "main-db threads_running 탐지 후 10m: 80→90") || !strings.Contains(it.Summary, "n=3") {
		t.Errorf("post window summary = %q", it.Summary)
	}
	if it.ID != "E"+strconv.Itoa(pre+1) || len(ic.Evidence) != pre+1 {
		t.Errorf("post item id = %s (evidence %d → %d)", it.ID, pre, len(ic.Evidence))
	}
	if len(e.tg.Sends()) != sends || len(e.tg.Edits()) != edits {
		t.Error("post window must not send or edit a message by itself")
	}
	// Captured once: recovery does not add another item.
	mustHandle(t, e.m, resolve("main-db", "db_threads", t0.Add(11*time.Minute)))
	ic, _ = e.store.Context(1)
	n := 0
	for _, x := range ic.Evidence {
		if strings.Contains(x.Summary, "탐지 후") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("post items = %d, want 1", n)
	}
}

// Recovery before MetricWindow elapsed: the partial post window is captured.
func TestPostDetectionWindowAtRecovery(t *testing.T) {
	clk := newFakeClock()
	e := newEnv(t, func(d *Deps) { d.Analyzer = nil; d.Now = clk.Now; d.After = clk.After })
	seedWindowSeries(e.store)
	mustHandle(t, e.m, metricFire("main-db", "db_threads", "threads_running", 80))
	clk.Set(t0.Add(3 * time.Minute))
	mustHandle(t, e.m, resolve("main-db", "db_threads", t0.Add(3*time.Minute)))

	ic, _ := e.store.Context(1)
	it, ok := postItem(ic)
	if !ok {
		t.Fatalf("post window not stored at recovery: %+v", ic.Evidence)
	}
	if !strings.Contains(it.Summary, "탐지 후 3m: 80→85") || !strings.Contains(it.Summary, "n=2") {
		t.Errorf("post window summary = %q", it.Summary)
	}
}

// AI analysis running after MetricWindow has elapsed sees the post window.
func TestPostDetectionWindowBeforeLateAnalysis(t *testing.T) {
	clk := newFakeClock()
	e := newEnv(t, func(d *Deps) { d.Now = clk.Now; d.After = clk.After; d.AIDelay = 200 * time.Millisecond })
	seedWindowSeries(e.store)
	if err := e.m.Handle(context.Background(), metricFire("main-db", "db_threads", "threads_running", 80)); err != nil {
		t.Fatal(err)
	}
	clk.Set(t0.Add(11 * time.Minute)) // AIDelay longer than MetricWindow
	e.m.Wait()

	calls := e.ai.Calls()
	if len(calls) != 1 {
		t.Fatalf("AI calls = %d", len(calls))
	}
	if it, ok := postItem(calls[0]); !ok || !strings.Contains(it.Summary, "탐지 후 10m") {
		t.Errorf("AI input lacks post window: %+v", calls[0].Evidence)
	}
	ic, _ := e.store.Context(1)
	if _, ok := postItem(ic); !ok {
		t.Error("post window not saved")
	}
}
