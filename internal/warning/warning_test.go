package warning

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
	"github.com/Devterse/TerseWatch/internal/testutil"
)

var t0 = time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type seriesKey struct {
	target, metric string
	labels         string // notify.FormatLabels form
	g              domain.Granularity
}

// fakeStore implements Store in memory.
type fakeStore struct {
	mu        sync.Mutex
	latest    map[string][]domain.Metric
	labelSets map[string][]map[string]string // target/metric -> label sets
	series    map[seriesKey][]domain.MetricPoint
	notified  map[string]time.Time
	latestErr error
	labelsErr error
	notifErr  error // LastNotified and SetLastNotified
	calls     []seriesKey
	setCalls  int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		latest:    map[string][]domain.Metric{},
		labelSets: map[string][]map[string]string{},
		series:    map[seriesKey][]domain.MetricPoint{},
		notified:  map[string]time.Time{},
	}
}

func needDeadline(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("store call without timeout")
	}
	return nil
}

func (s *fakeStore) LatestMetrics(ctx context.Context, target string) ([]domain.Metric, error) {
	if err := needDeadline(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.latestErr != nil {
		return nil, s.latestErr
	}
	return s.latest[target], nil
}

func (s *fakeStore) SeriesLabels(ctx context.Context, target, metric string) ([]map[string]string, error) {
	if err := needDeadline(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.labelsErr != nil {
		return nil, s.labelsErr
	}
	return s.labelSets[target+"/"+metric], nil
}

func (s *fakeStore) MetricSeriesFor(ctx context.Context, target, metric string, labels map[string]string, g domain.Granularity, from, to time.Time) ([]domain.MetricPoint, error) {
	if err := needDeadline(ctx); err != nil {
		return nil, err
	}
	if to.Sub(from) != Lookback {
		return nil, errors.New("unexpected window")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := seriesKey{target, metric, notify.FormatLabels(labels), g}
	s.calls = append(s.calls, k)
	return s.series[k], nil
}

func (s *fakeStore) LastNotified(ctx context.Context, key string) (time.Time, error) {
	if err := needDeadline(ctx); err != nil {
		return time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notifErr != nil {
		return time.Time{}, s.notifErr
	}
	return s.notified[key], nil
}

func (s *fakeStore) SetLastNotified(ctx context.Context, key string, at time.Time) error {
	if err := needDeadline(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setCalls++
	if s.notifErr != nil {
		return s.notifErr
	}
	s.notified[key] = at
	return nil
}

// set registers an unlabelled target/metric series of values ending at end.
func (s *fakeStore) set(target, metric, unit string, g domain.Granularity, end time.Time, step time.Duration, values ...float64) {
	s.setL(target, metric, nil, unit, g, end, step, values...)
}

// setL registers one labelled series of values ending at end.
func (s *fakeStore) setL(target, metric string, labels map[string]string, unit string, g domain.Granularity, end time.Time, step time.Duration, values ...float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest[target] = append(s.latest[target], domain.Metric{Target: target, Name: metric, Labels: labels, Unit: unit, Value: values[len(values)-1], At: end})
	if len(labels) > 0 {
		lk := target + "/" + metric
		known := false
		for _, l := range s.labelSets[lk] {
			if notify.FormatLabels(l) == notify.FormatLabels(labels) {
				known = true
			}
		}
		if !known {
			s.labelSets[lk] = append(s.labelSets[lk], labels)
		}
	}
	pts := make([]domain.MetricPoint, len(values))
	for i, v := range values {
		pts[i] = domain.MetricPoint{At: end.Add(-time.Duration(len(values)-1-i) * step), Value: v, Min: v, Max: v, Count: 1}
	}
	s.series[seriesKey{target, metric, notify.FormatLabels(labels), g}] = pts
}

// fakeNotifier is the shared recording testutil.Notifier (a failing send is
// not recorded) under the short name these tests use.
type fakeNotifier struct{ testutil.Notifier }

func (n *fakeNotifier) sent() []domain.AlertMessage { return n.Sends() }

func diskRule() config.Rule {
	return config.Rule{Name: "disk_trend", Target: "host", Metric: "disk.used_percent", Op: ">", Value: 100, Kind: config.RuleKindTrend, Within: config.Duration(24 * time.Hour)}
}

// rising disk: +1%/5m from 80 to 91 => ~9 points * 5m = 45m to 100.
func risingDisk() []float64 { return []float64{80, 81, 82, 83, 84, 85, 86, 87, 88, 89, 90, 91} }

type fixture struct {
	clk   *clock
	store *fakeStore
	note  *fakeNotifier
	mute  *notify.Mute
	chk   *Checker
}

func newFixture(rules []config.Rule, targets ...string) *fixture {
	f := &fixture{clk: &clock{t: t0}, store: newFakeStore(), note: &fakeNotifier{}}
	f.mute = notify.NewMute(f.clk.now)
	var ts []config.Target
	for _, n := range targets {
		ts = append(ts, config.Target{Name: n})
	}
	f.chk = New(Deps{Store: f.store, Notifier: f.note, Rules: rules, Targets: ts, Mute: f.mute, Now: f.clk.now, Cooldown: 6 * time.Hour})
	return f
}

func TestFiresOnceWithKoreanMessage(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.chk.Check(context.Background())
	msgs := f.note.sent()
	if len(msgs) != 1 {
		t.Fatalf("sent %d, want 1", len(msgs))
	}
	want := "⚠️ 조기 경보: host 디스크 사용률 91% → 약 45분 후 100% 도달 예상 (규칙 disk_trend)"
	if msgs[0].Kind != domain.MsgWarning || msgs[0].Text != want {
		t.Fatalf("got %q (%s), want %q", msgs[0].Text, msgs[0].Kind, want)
	}
}

func TestCooldown(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	ctx := context.Background()
	f.chk.Check(ctx)
	f.clk.add(15 * time.Minute)
	f.chk.Check(ctx)
	f.clk.add(5*time.Hour + 44*time.Minute) // 5h59m after the first send
	f.chk.Check(ctx)
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("sent %d within cooldown, want 1", n)
	}
	f.clk.add(time.Minute) // 6h: cooldown over
	f.chk.Check(ctx)
	if n := len(f.note.sent()); n != 2 {
		t.Fatalf("sent %d after cooldown, want 2", n)
	}
}

func TestNotEnoughData(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	// 5 rollup points and 5 raw points: still below MinPoints.
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, 80, 85, 90, 95, 99)
	f.store.set("host", "disk.used_percent", "%", domain.GranRaw, t0, 15*time.Second, 95, 96, 97, 98, 99)
	f.chk.Check(context.Background())
	if n := len(f.note.sent()); n != 0 {
		t.Fatalf("sent %d with insufficient data", n)
	}
	// Unknown metric on the target: nothing is queried or sent.
	f2 := newFixture([]config.Rule{diskRule()}, "host")
	f2.chk.Check(context.Background())
	if len(f2.note.sent()) != 0 || len(f2.store.calls) != 0 {
		t.Fatal("target without the metric must be skipped")
	}
}

func TestFallsBackToRaw(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, 80, 81)
	f.store.set("host", "disk.used_percent", "%", domain.GranRaw, t0, time.Minute, 90, 91, 92, 93, 94, 95, 96, 97)
	f.chk.Check(context.Background())
	msgs := f.note.sent()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, "97%") || !strings.Contains(msgs[0].Text, "약 3분 후") {
		t.Fatalf("raw fallback: %+v", msgs)
	}
	if got := f.store.calls; len(got) != 2 || got[0].g != domain.Gran5m || got[1].g != domain.GranRaw {
		t.Fatalf("calls %+v", got)
	}
}

func TestRisingVsNotRising(t *testing.T) {
	cases := []struct {
		name   string
		op     string
		limit  float64
		values []float64
		fire   bool
	}{
		{"flat", ">", 100, []float64{80, 80, 80, 80, 80, 80, 80}, false},
		{"falling for >", ">", 100, []float64{91, 90, 89, 88, 87, 86, 85}, false},
		{"rising too slowly", ">", 100, []float64{80, 80.01, 80.02, 80.03, 80.04, 80.05, 80.06}, false},
		{"already exceeded", ">", 100, []float64{100, 101, 102, 103, 104, 105, 106}, false},
		{"falling above limit for > (wrong direction)", ">", 50, []float64{70, 68, 66, 64, 62, 60, 58}, false},
		{"falling for <", "<", 50, []float64{70, 68, 66, 64, 62, 60, 58}, true},
		{"rising for <", "<", 50, []float64{58, 60, 62, 64, 66, 68, 70}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := config.Rule{Name: "r", Target: "app", Metric: "m", Op: tc.op, Value: tc.limit, Kind: config.RuleKindTrend, Within: config.Duration(24 * time.Hour)}
			f := newFixture([]config.Rule{r}, "app")
			f.store.set("app", "m", "", domain.Gran5m, t0, 5*time.Minute, tc.values...)
			f.chk.Check(context.Background())
			if got := len(f.note.sent()) == 1; got != tc.fire {
				t.Fatalf("fired = %v, want %v (%+v)", got, tc.fire, f.note.sent())
			}
		})
	}
}

func TestWithinHorizon(t *testing.T) {
	r := diskRule()
	r.Within = config.Duration(30 * time.Minute) // ETA is ~45m
	f := newFixture([]config.Rule{r}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.chk.Check(context.Background())
	if n := len(f.note.sent()); n != 0 {
		t.Fatalf("ETA beyond Within must not warn, sent %d", n)
	}
}

func TestMute(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.mute.MuteFor(30 * time.Minute)
	ctx := context.Background()
	f.chk.Check(ctx)
	if n := len(f.note.sent()); n != 0 {
		t.Fatalf("sent %d while muted", n)
	}
	f.clk.add(31 * time.Minute) // mute expired; no cooldown was started
	f.chk.Check(ctx)
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("sent %d after unmute, want 1", n)
	}
}

func TestMuteDoesNotMark(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.mute.MuteFor(30 * time.Minute)
	f.chk.Check(context.Background())
	if f.store.setCalls != 0 || len(f.store.notified) != 0 {
		t.Fatalf("muted warning must not be marked: %d set calls, %v", f.store.setCalls, f.store.notified)
	}
}

func TestWildcard(t *testing.T) {
	r := config.Rule{Name: "mem_trend", Target: "*", Metric: "memory.used_percent", Op: ">=", Value: 95, Kind: config.RuleKindTrend, Within: config.Duration(24 * time.Hour)}
	f := newFixture([]config.Rule{r}, "web1", "web2", "db")
	f.store.set("web1", "memory.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, 70, 72, 74, 76, 78, 80)
	f.store.set("web2", "memory.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, 60, 60, 60, 60, 60, 60) // flat
	f.store.set("db", "mysql.threads_connected", "count", domain.Gran5m, t0, 5*time.Minute, 1, 2, 3, 4, 5, 6) // no such metric
	ctx := context.Background()
	f.chk.Check(ctx)
	msgs := f.note.sent()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, "web1 memory.used_percent 80%") || !strings.Contains(msgs[0].Text, "(규칙 mem_trend)") {
		t.Fatalf("wildcard: %+v", msgs)
	}
	for _, c := range f.store.calls {
		if c.target == "db" {
			t.Fatal("target without the metric must not be queried")
		}
	}
	// Cooldown is per target: web2 starts rising and warns while web1 is cooling.
	f.store.set("web2", "memory.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, 80, 82, 84, 86, 88, 90)
	f.clk.add(15 * time.Minute)
	f.chk.Check(ctx)
	msgs = f.note.sent()
	if len(msgs) != 2 || !strings.Contains(msgs[1].Text, "web2") {
		t.Fatalf("per-target cooldown: %+v", msgs)
	}
}

func TestErrorsAreIsolated(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.store.latestErr = errors.New("db locked")
	ctx := context.Background()
	f.chk.Check(ctx) // logged, no panic
	if len(f.note.sent()) != 0 {
		t.Fatal("must not send on store error")
	}
	f.store.latestErr = nil
	f.note.SetSendErr(errors.New("telegram down"))
	f.chk.Check(ctx)
	f.note.SetSendErr(nil)
	f.clk.add(15 * time.Minute)
	f.chk.Check(ctx) // failed send did not start a cooldown
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("sent %d, want 1 after send failure retry", n)
	}
}

func TestNonTrendRulesIgnored(t *testing.T) {
	r := diskRule()
	r.Kind = "threshold"
	f := newFixture([]config.Rule{r}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.chk.Check(context.Background())
	if len(f.note.sent()) != 0 {
		t.Fatal("threshold rules must be ignored")
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.set("host", "disk.used_percent", "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	c := New(Deps{Store: f.store, Notifier: f.note, Rules: []config.Rule{diskRule()}, Now: f.clk.now, Every: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	deadline := time.After(5 * time.Second)
	for len(f.note.sent()) == 0 {
		select {
		case <-deadline:
			t.Fatal("Run never checked")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("Run sent %d, want 1 (cooldown)", n)
	}
}

func diskPath(p string) map[string]string { return map[string]string{"path": p} }

func TestPerSeriesWarnIndependently(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	// /data: +1%/5m from 80 to 91 (~45m to 100). /var: +0.5%/5m from 60 to
	// 65.5 (~5h50m). /: flat, stays silent.
	vals := make([]float64, 12)
	for i := range vals {
		vals[i] = 60 + 0.5*float64(i)
	}
	f.store.setL("host", "disk.used_percent", diskPath("/data"), "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.store.setL("host", "disk.used_percent", diskPath("/"), "%", domain.Gran5m, t0, 5*time.Minute, 50, 50, 50, 50, 50, 50, 50, 50)
	f.store.setL("host", "disk.used_percent", diskPath("/var"), "%", domain.Gran5m, t0, 5*time.Minute, vals...)
	ctx := context.Background()
	f.chk.Check(ctx)
	msgs := f.note.sent()
	if len(msgs) != 2 {
		t.Fatalf("sent %d, want 2: %+v", len(msgs), msgs)
	}
	want := "⚠️ 조기 경보: host 디스크 사용률{path=/data} 91% → 약 45분 후 100% 도달 예상 (규칙 disk_trend)"
	if msgs[0].Text != want {
		t.Fatalf("got %q, want %q", msgs[0].Text, want)
	}
	if !strings.Contains(msgs[1].Text, "디스크 사용률{path=/var} 65.5%") {
		t.Fatalf("second warning %q", msgs[1].Text)
	}
	for _, m := range msgs {
		if strings.Contains(m.Text, "{path=/}") {
			t.Fatalf("flat path warned: %q", m.Text)
		}
	}
	for _, p := range []string{"/data", "/var"} {
		if f.store.notified[domain.AlertKey("disk_trend", "host", diskPath(p))].IsZero() {
			t.Fatalf("cooldown for %s not persisted under its series key: %v", p, f.store.notified)
		}
	}
	if !f.store.notified[domain.AlertKey("disk_trend", "host", diskPath("/"))].IsZero() {
		t.Fatal("silent path must not be marked")
	}

	// Cooldown is per series: / starts rising and warns while the others cool.
	f.store.setL("host", "disk.used_percent", diskPath("/"), "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.clk.add(15 * time.Minute)
	f.chk.Check(ctx)
	msgs = f.note.sent()
	if len(msgs) != 3 || !strings.Contains(msgs[2].Text, "{path=/}") {
		t.Fatalf("per-series cooldown: %+v", msgs)
	}
}

func TestCooldownSurvivesRestart(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.setL("host", "disk.used_percent", diskPath("/data"), "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	ctx := context.Background()
	f.chk.Check(ctx)
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("sent %d, want 1", n)
	}
	// Restart: a new Checker (empty memory) sharing the same store.
	restarted := func() *Checker {
		return New(Deps{Store: f.store, Notifier: f.note, Rules: []config.Rule{diskRule()}, Mute: f.mute, Now: f.clk.now, Cooldown: 6 * time.Hour})
	}
	f.clk.add(time.Hour)
	restarted().Check(ctx)
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("restart resent within cooldown: %d", n)
	}
	f.clk.add(5 * time.Hour) // 6h after the first send
	restarted().Check(ctx)
	if n := len(f.note.sent()); n != 2 {
		t.Fatalf("sent %d after cooldown, want 2", n)
	}
}

func TestCooldownStoreErrorFallsBackToMemory(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.setL("host", "disk.used_percent", diskPath("/data"), "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.store.notifErr = errors.New("database is locked")
	ctx := context.Background()
	f.chk.Check(ctx) // read fails -> not cooling -> sends; persist fails -> logged
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("store error must not block the warning: sent %d", n)
	}
	if f.store.setCalls != 1 {
		t.Fatalf("SetLastNotified calls %d, want 1", f.store.setCalls)
	}
	f.clk.add(15 * time.Minute)
	f.chk.Check(ctx) // in-memory mark still suppresses
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("in-memory fallback resent: %d", n)
	}
	// Store recovers: the in-memory mark keeps suppressing until Cooldown.
	f.store.notifErr = nil
	f.clk.add(time.Hour)
	f.chk.Check(ctx)
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("resent after store recovery within cooldown: %d", n)
	}
}

func TestSeriesLabelsErrorIsIsolated(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	f.store.setL("host", "disk.used_percent", diskPath("/data"), "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	f.store.labelsErr = errors.New("db locked")
	ctx := context.Background()
	f.chk.Check(ctx)
	if len(f.note.sent()) != 0 {
		t.Fatal("must not send when label sets are unknown")
	}
	f.store.labelsErr = nil
	f.chk.Check(ctx)
	if n := len(f.note.sent()); n != 1 {
		t.Fatalf("sent %d after recovery, want 1", n)
	}
}

func TestSeriesCap(t *testing.T) {
	f := newFixture([]config.Rule{diskRule()}, "host")
	var logs bytes.Buffer
	var logMu sync.Mutex
	f.chk = New(Deps{Store: f.store, Notifier: f.note, Rules: []config.Rule{diskRule()}, Mute: f.mute, Now: f.clk.now,
		Cooldown: 6 * time.Hour, Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: &logs, mu: &logMu}, nil))})
	for i := 0; i < MaxSeries+5; i++ {
		f.store.setL("host", "disk.used_percent", diskPath(fmt.Sprintf("/mnt/%02d", i)), "%", domain.Gran5m, t0, 5*time.Minute, risingDisk()...)
	}
	ctx := context.Background()
	f.chk.Check(ctx)
	f.clk.add(15 * time.Minute)
	f.chk.Check(ctx)
	msgs := f.note.sent()
	if len(msgs) != MaxSeries {
		t.Fatalf("sent %d, want cap %d", len(msgs), MaxSeries)
	}
	for _, m := range msgs {
		if strings.Contains(m.Text, fmt.Sprintf("/mnt/%02d", MaxSeries)) {
			t.Fatalf("series beyond the cap warned: %q", m.Text)
		}
	}
	logMu.Lock()
	n := strings.Count(logs.String(), "too many series")
	logMu.Unlock()
	if n != 1 {
		t.Fatalf("cap logged %d times, want once", n)
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
