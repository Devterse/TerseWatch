package logcollector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func errorsMetric(t *testing.T, res domain.CollectResult) float64 {
	t.Helper()
	return metricValue(t, res, "log.errors")
}

func pollMetric(t *testing.T, res domain.CollectResult) float64 {
	t.Helper()
	return metricValue(t, res, "log.errors_poll")
}

func metricValue(t *testing.T, res domain.CollectResult, name string) float64 {
	t.Helper()
	for _, m := range res.Metrics {
		if m.Name == name {
			return m.Value
		}
	}
	t.Fatalf("%s metric missing", name)
	return 0
}

func newTestTarget(t *testing.T, patterns ...string) (string, domain.TargetSet) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "2026-12-19 ERROR before start must be ignored\n")
	ts, err := New(config.Target{Name: "terselog", Type: config.TypeLog, Log: &config.LogTarget{Path: p, Patterns: patterns}}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	return p, ts
}

func TestCollectNewErrors(t *testing.T) {
	p, ts := newTestTarget(t)
	c := ts.Collectors[0].Collector
	if c.Name() != "log:terselog:stream" || ts.Collectors[0].Interval != 2*time.Second {
		t.Fatal("naming / stream interval")
	}
	res, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Logs) != 0 || errorsMetric(t, res) != 0 || pollMetric(t, res) != 0 {
		t.Fatal("pre-existing lines must be ignored (both metrics emitted as 0)")
	}

	appendFile(t, p, "2026-12-19 10:00:01 INFO all good\n"+
		"2026-12-19 10:00:02 ERROR order 12345 failed for user \"alice\" id=550e8400-e29b-41d4-a716-446655440000\n"+
		"2026-12-19 10:00:03 ERROR order 999 failed for user \"bob\" id=6ba7b810-9dad-11d1-80b4-00c04fd430c8\n")
	res, err = c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if errorsMetric(t, res) != 2 || pollMetric(t, res) != 2 || len(res.Logs) != 2 {
		t.Fatalf("want 2 errors, got %v / %v / %d", errorsMetric(t, res), pollMetric(t, res), len(res.Logs))
	}
	if res.Logs[0].Template != res.Logs[1].Template {
		t.Fatalf("templates should match:\n%s\n%s", res.Logs[0].Template, res.Logs[1].Template)
	}
	if res.Logs[0].Level != "ERROR" || res.Logs[0].Target != "terselog" {
		t.Fatalf("event %+v", res.Logs[0])
	}
	if !strings.Contains(res.Logs[0].Message, "alice") {
		t.Fatal("message must keep the raw line")
	}

	res, _ = c.Collect(context.Background())
	if pollMetric(t, res) != 0 {
		t.Fatal("no new lines => per-poll 0")
	}
	if errorsMetric(t, res) != 2 {
		t.Fatalf("errors stay in the 60s window, got %v", errorsMetric(t, res))
	}
}

func TestCollectCapsEvents(t *testing.T) {
	p, ts := newTestTarget(t)
	c := ts.Collectors[0].Collector
	_, _ = c.Collect(context.Background())
	var b strings.Builder
	for i := range MaxEventsPerPoll + 50 {
		fmt.Fprintf(&b, "ERROR boom %d\n", i)
	}
	appendFile(t, p, b.String())
	res, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Logs) != MaxEventsPerPoll {
		t.Fatalf("events = %d, want cap %d", len(res.Logs), MaxEventsPerPoll)
	}
	if errorsMetric(t, res) != MaxEventsPerPoll+50 || pollMetric(t, res) != MaxEventsPerPoll+50 {
		t.Fatalf("count must include all matches, got %v / %v", errorsMetric(t, res), pollMetric(t, res))
	}
}

func TestCustomPatternsAndBadPattern(t *testing.T) {
	p, ts := newTestTarget(t, `(?i)exception`, `\bFATAL\b`)
	c := ts.Collectors[0].Collector
	_, _ = c.Collect(context.Background())
	appendFile(t, p, "java.lang.NullPointerException at Foo\nERROR not matched\nFATAL dead\n")
	res, _ := c.Collect(context.Background())
	if len(res.Logs) != 2 || res.Logs[1].Level != "FATAL" {
		t.Fatalf("got %+v", res.Logs)
	}
	if _, err := New(config.Target{Name: "x", Log: &config.LogTarget{Path: p, Patterns: []string{"("}}}, config.Intervals{}); err == nil {
		t.Fatal("bad regex should fail")
	}
	if _, err := New(config.Target{Name: "x"}, config.Intervals{}); err == nil {
		t.Fatal("missing path should fail")
	}
}

func TestSnapshotDistinctTemplates(t *testing.T) {
	p, ts := newTestTarget(t)
	c := ts.Collectors[0].Collector
	_, _ = c.Collect(context.Background())
	var b strings.Builder
	for i := range 30 {
		fmt.Fprintf(&b, "ERROR kind-%c failed after %d ms\n", 'A'+rune(i), i)
	}
	b.WriteString("ERROR kind-Z failed after 7 ms\n") // repeat of an existing template
	b.WriteString("ERROR " + strings.Repeat("y", 1000) + "\n")
	appendFile(t, p, b.String())

	// Snapshot concurrently with Collect must be race-free.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = ts.Snapshotter.Snapshot(context.Background())
	}()
	_, _ = c.Collect(context.Background())
	wg.Wait()

	ev, err := ts.Snapshotter.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Items) != DefaultRecent {
		t.Fatalf("items = %d, want %d", len(ev.Items), DefaultRecent)
	}
	if !strings.Contains(ev.Items[0].Summary, "yyyy") || len(ev.Items[0].Summary) > 400 {
		t.Fatalf("newest first and clipped: %q", ev.Items[0].Summary)
	}
	if !strings.Contains(ev.Items[1].Summary, "[x2") || !strings.Contains(ev.Items[1].Summary, "kind-Z") {
		t.Fatalf("repeat should be counted and moved to newest: %q", ev.Items[1].Summary)
	}
	for _, it := range ev.Items {
		if it.Kind != domain.EvidenceLog || it.Priority != domain.PriorityLog || it.ID != "" {
			t.Fatalf("bad item %+v", it)
		}
	}
}

func TestTemplate(t *testing.T) {
	cases := map[string]string{
		`ERROR user 42 not found`:                                     `ERROR user <n> not found`,
		`ERROR key 'session:abc' expired`:                             `ERROR key <str> expired`,
		`ERROR ptr 0xdeadBEEF trace=4bf92f3577b34da6a3ce929d0e0e4736`: `ERROR ptr <hex> trace=<hex>`,
		`ERROR req 123e4567-e89b-12d3-a456-426614174000  took 1.5s`:   `ERROR req <uuid> took <n>s`,
		`ERROR deadbeef word stays`:                                   `ERROR deadbeef word stays`,
	}
	for in, want := range cases {
		if got := Template(in); got != want {
			t.Errorf("Template(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDetectLevel(t *testing.T) {
	cases := map[string]string{"x ERROR y": "ERROR", "[warn] z": "WARN", "panic: crit": "FATAL", "CRITICAL boom": "FATAL", "matched by custom": "ERROR"}
	for in, want := range cases {
		if got := detectLevel(in); got != want {
			t.Errorf("detectLevel(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeClock is a manually advanced clock for the collector.
type fakeClock struct{ t time.Time }

func (f *fakeClock) now() time.Time      { return f.t }
func (f *fakeClock) add(d time.Duration) { f.t = f.t.Add(d) }
func newFakeClock() *fakeClock           { return &fakeClock{t: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)} }
func clocked(t *testing.T, ts domain.TargetSet, clk *fakeClock) *Collector {
	t.Helper()
	c, ok := ts.Collectors[0].Collector.(*Collector)
	if !ok {
		t.Fatal("collector type")
	}
	c.now = clk.now
	return c
}

func errLines(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "ERROR boom %d\n", i)
	}
	return b.String()
}

func TestErrorsWindowSlidesAndExpires(t *testing.T) {
	p, ts := newTestTarget(t)
	clk := newFakeClock()
	c := clocked(t, ts, clk)
	ctx := context.Background()
	_, _ = c.Collect(ctx) // skip pre-existing

	steps := []struct {
		advance    time.Duration
		lines      int
		wantWindow float64
	}{
		{2 * time.Second, 3, 3},  // t=2: 3
		{20 * time.Second, 4, 7}, // t=22: 3+4
		{20 * time.Second, 0, 7}, // t=42: nothing new, still in window
		{19 * time.Second, 0, 7}, // t=61: bucket t=2 still inside (61-60=1 < 2)
		{time.Second, 0, 4},      // t=62: bucket t=2 expired (exclusive lower bound)
		{30 * time.Second, 1, 1}, // t=92: bucket t=22 expired, new one
		{60 * time.Second, 0, 0}, // t=152: everything expired
		{5 * time.Minute, 2, 2},  // long gap, stale buckets do not leak in
	}
	for i, st := range steps {
		clk.add(st.advance)
		if st.lines > 0 {
			appendFile(t, p, errLines(st.lines))
		}
		res, err := c.Collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := errorsMetric(t, res); got != st.wantWindow {
			t.Fatalf("step %d: log.errors = %v, want %v", i, got, st.wantWindow)
		}
		if got := pollMetric(t, res); got != float64(st.lines) {
			t.Fatalf("step %d: log.errors_poll = %v, want %d", i, got, st.lines)
		}
	}
}

func TestErrorsWindowRingReuse(t *testing.T) {
	// More seconds than ring slots: buckets from an earlier lap must be
	// reset when reused, not accumulated.
	w := newErrorWindow(ErrorWindow)
	clk := newFakeClock()
	for range 300 {
		w.add(clk.t, 1)
		clk.add(time.Second)
	}
	clk.add(-time.Second)
	if got := w.sum(clk.t); got != 60 {
		t.Fatalf("sum = %d, want 60", got)
	}
	if len(w.buckets) != 60 {
		t.Fatalf("ring must stay bounded, len = %d", len(w.buckets))
	}
	// Clock jumped backwards: buckets "in the future" are ignored.
	if got := w.sum(clk.t.Add(-10 * time.Minute)); got != 0 {
		t.Fatalf("backwards clock sum = %d, want 0", got)
	}
}

func TestErrorsWindowIntervalIndependent(t *testing.T) {
	// The same error stream (one error per second for 3 minutes) polled at
	// 1s and at 5s must report the same 60s count at common poll times.
	run := func(interval time.Duration) map[time.Duration]float64 {
		p, ts := newTestTarget(t)
		clk := newFakeClock()
		c := clocked(t, ts, clk)
		ctx := context.Background()
		_, _ = c.Collect(ctx)
		out := map[time.Duration]float64{}
		written := 0
		for elapsed := interval; elapsed <= 3*time.Minute; elapsed += interval {
			clk.add(interval)
			due := int(elapsed / time.Second) // errors emitted up to now
			if n := due - written; n > 0 {
				appendFile(t, p, errLines(n))
				written = due
			}
			res, err := c.Collect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			out[elapsed] = errorsMetric(t, res)
		}
		return out
	}
	fast, slow := run(time.Second), run(5*time.Second)
	for _, at := range []time.Duration{time.Minute, 90 * time.Second, 2 * time.Minute, 3 * time.Minute} {
		if fast[at] != 60 || slow[at] != 60 {
			t.Fatalf("at %v: 1s poll = %v, 5s poll = %v, want 60 both", at, fast[at], slow[at])
		}
	}
}

// Regression (verify A/D3, overlay TestVerifyCloseDuringCollectRace): Close
// called while a Collect is reading a large append must not race.
func TestCloseDuringCollectNoRace(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := newCollector("app", p, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Collect(context.Background()) // open at EOF
	appendFile(t, p, strings.Repeat("ERROR boom 123\n", 200000))
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = c.Collect(context.Background()) }()
	_ = c.Close()
	wg.Wait()
}

// Regression (A1 R2): while the log file cannot be read the collector must
// not report log.errors=0 (which hides the problem and keeps the no-data
// path from applying): it returns the error and no metric, logs the
// transition once at Warn and the way back once at Info.
func TestUnreadableFileReportsErrorNotZero(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	p := filepath.Join(t.TempDir(), "app.log")
	appendFile(t, p, "ERROR old, before the permission fix\n")
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	ts, err := New(config.Target{Name: "terselog", Type: config.TypeLog, Log: &config.LogTarget{Path: p}}, config.Intervals{}, WithLogger(logger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	c := ts.Collectors[0].Collector

	for i := range 3 {
		res, err := c.Collect(context.Background())
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("poll %d: want permission error, got %v", i, err)
		}
		if len(res.Metrics) != 0 {
			t.Fatalf("poll %d: no metric expected while unreadable, got %+v", i, res.Metrics)
		}
	}
	if n := strings.Count(buf.String(), "log file unreadable"); n != 1 {
		t.Fatalf("want exactly one Warn, got %d:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("transition must be logged at Warn:\n%s", buf.String())
	}

	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := errorsMetric(t, res); v != 0 {
		t.Fatalf("old lines must not be replayed once readable, log.errors=%v", v)
	}
	appendFile(t, p, "ERROR new\n")
	res, err = c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := errorsMetric(t, res); v != 1 {
		t.Fatalf("log.errors=%v, want 1", v)
	}
	if n := strings.Count(buf.String(), "log file readable again"); n != 1 {
		t.Fatalf("want exactly one Info on recovery, got %d:\n%s", n, buf.String())
	}
}

// A missing file is unreadable too: no metric until it appears.
func TestMissingFileReportsNoMetric(t *testing.T) {
	p := filepath.Join(t.TempDir(), "later.log")
	ts, err := New(config.Target{Name: "terselog", Type: config.TypeLog, Log: &config.LogTarget{Path: p}}, config.Intervals{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	c := ts.Collectors[0].Collector
	res, err := c.Collect(context.Background())
	if !errors.Is(err, fs.ErrNotExist) || len(res.Metrics) != 0 {
		t.Fatalf("want ErrNotExist and no metric, got err=%v metrics=%+v", err, res.Metrics)
	}
	appendFile(t, p, "ERROR first\n")
	res, err = c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := errorsMetric(t, res); v != 1 {
		t.Fatalf("log.errors=%v, want 1 (file created after start is read from the start)", v)
	}
}
