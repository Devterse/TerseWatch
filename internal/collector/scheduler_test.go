package collector

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

type fakeCollector struct {
	name    string
	target  string
	tier    domain.Tier
	collect func(ctx context.Context) (domain.CollectResult, error)

	calls    atomic.Int32
	inflight atomic.Int32
	maxConc  atomic.Int32
}

func (f *fakeCollector) Name() string { return f.name }

func (f *fakeCollector) Collect(ctx context.Context) (domain.CollectResult, error) {
	f.calls.Add(1)
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		m := f.maxConc.Load()
		if n <= m || f.maxConc.CompareAndSwap(m, n) {
			break
		}
	}
	return f.collect(ctx)
}

// entry schedules f with the target and tier its constructor would set.
func entry(f *fakeCollector, interval, timeout time.Duration) domain.ScheduledCollector {
	return domain.ScheduledCollector{Collector: f, Target: f.target, Tier: f.tier, Interval: interval, Timeout: timeout}
}

type recorder struct {
	mu  sync.Mutex
	got []domain.CollectResult
}

func (r *recorder) sink(_ context.Context, res domain.CollectResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, res)
}

func (r *recorder) byTarget(t string) []domain.CollectResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []domain.CollectResult
	for _, g := range r.got {
		if g.Target == t {
			out = append(out, g)
		}
	}
	return out
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", d)
}

func runScheduler(t *testing.T, s *Scheduler) (cancel func()) {
	t.Helper()
	ctx, c := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	return func() {
		c()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("Run did not return after cancel")
		}
	}
}

func okResult(target string, tier domain.Tier) func(context.Context) (domain.CollectResult, error) {
	return func(context.Context) (domain.CollectResult, error) {
		return domain.CollectResult{Target: target, Tier: tier, Metrics: []domain.Metric{{Target: target, Name: "x", Value: 1}}}, nil
	}
}

func TestSchedulerDeliversPeriodically(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	f := &fakeCollector{name: "fake:a:metrics", target: "a", tier: domain.TierMetrics, collect: okResult("a", domain.TierMetrics)}
	s.Add(entry(f, 10*time.Millisecond, time.Second))
	stop := runScheduler(t, s)
	waitFor(t, 2*time.Second, func() bool { return len(rec.byTarget("a")) >= 3 })
	stop()
	for _, r := range rec.byTarget("a") {
		if r.At.IsZero() {
			t.Fatal("At not stamped")
		}
	}
}

func TestSchedulerIsolatesPanics(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	bad := &fakeCollector{name: "http:bad:liveness", target: "bad", tier: domain.TierLiveness, collect: func(context.Context) (domain.CollectResult, error) {
		panic("boom")
	}}
	good := &fakeCollector{name: "fake:good:metrics", target: "good", tier: domain.TierMetrics, collect: okResult("good", domain.TierMetrics)}
	s.Add(entry(bad, 10*time.Millisecond, time.Second))
	s.Add(entry(good, 10*time.Millisecond, time.Second))
	stop := runScheduler(t, s)
	waitFor(t, 2*time.Second, func() bool {
		return len(rec.byTarget("good")) >= 3 && len(rec.byTarget("bad")) >= 2
	})
	stop()
	for _, r := range rec.byTarget("bad") {
		if r.Up == nil || *r.Up {
			t.Fatalf("panicking liveness collector should report Up=false, got %+v", r)
		}
		if r.Tier != domain.TierLiveness {
			t.Fatalf("tier = %q", r.Tier)
		}
	}
}

func TestSchedulerTimeoutAndNoSelfConcurrency(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	release := make(chan struct{})
	hang := &fakeCollector{name: "x", target: "hang", tier: domain.TierLiveness,
		collect: func(context.Context) (domain.CollectResult, error) {
			<-release // ignores ctx on purpose
			return domain.CollectResult{}, nil
		}}
	s.Add(entry(hang, 5*time.Millisecond, 20*time.Millisecond))
	stop := runScheduler(t, s)
	waitFor(t, 2*time.Second, func() bool { return len(rec.byTarget("hang")) >= 1 })
	time.Sleep(60 * time.Millisecond) // many ticks elapse while still hung
	if c := hang.calls.Load(); c != 1 {
		t.Fatalf("hung collector called %d times, want 1 (ticks must be skipped)", c)
	}
	close(release)
	waitFor(t, 2*time.Second, func() bool { return hang.calls.Load() >= 3 })
	stop()
	if m := hang.maxConc.Load(); m != 1 {
		t.Fatalf("max concurrency = %d, want 1", m)
	}
	r := rec.byTarget("hang")[0]
	if r.Up == nil || *r.Up {
		t.Fatalf("timed-out liveness collect should be Up=false: %+v", r)
	}
}

func TestSchedulerErrorHandling(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	empty := &fakeCollector{name: "mysql:emptyerr:metrics", target: "emptyerr", tier: domain.TierMetrics, collect: func(context.Context) (domain.CollectResult, error) {
		return domain.CollectResult{}, errors.New("nope")
	}}
	partial := &fakeCollector{name: "host:partial:metrics", target: "partial", tier: domain.TierMetrics, collect: func(context.Context) (domain.CollectResult, error) {
		r, _ := okResult("partial", domain.TierMetrics)(context.Background())
		return r, errors.New("disk failed")
	}}
	live := &fakeCollector{name: "http:live:liveness", target: "live", tier: domain.TierLiveness, collect: func(context.Context) (domain.CollectResult, error) {
		return domain.CollectResult{Target: "live", Tier: domain.TierLiveness}, nil
	}}
	for _, f := range []*fakeCollector{empty, partial, live} {
		s.Add(entry(f, 10*time.Millisecond, time.Second))
	}
	stop := runScheduler(t, s)
	waitFor(t, 2*time.Second, func() bool {
		return empty.calls.Load() >= 3 && len(rec.byTarget("partial")) >= 2 && len(rec.byTarget("live")) >= 1
	})
	stop()
	if n := len(rec.byTarget("emptyerr")); n != 0 {
		t.Fatalf("failed metrics collect without data should not be delivered, got %d", n)
	}
	if l := rec.byTarget("live")[0]; l.Up == nil || !*l.Up {
		t.Fatalf("successful liveness collect without Up should default to Up=true")
	}
}

func TestSchedulerSinkPanicIsolated(t *testing.T) {
	var n atomic.Int32
	s := NewScheduler(func(context.Context, domain.CollectResult) {
		n.Add(1)
		panic("sink boom")
	}, nil, WithMaxJitter(0))
	f := &fakeCollector{name: "fake:a:metrics", target: "a", tier: domain.TierMetrics, collect: okResult("a", domain.TierMetrics)}
	s.Add(entry(f, 5*time.Millisecond, time.Second))
	stop := runScheduler(t, s)
	waitFor(t, 2*time.Second, func() bool { return n.Load() >= 3 })
	stop()
}

func TestSchedulerAddWhileRunningAndRunTwice(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	stop := runScheduler(t, s)
	waitFor(t, time.Second, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.runCtx != nil
	})
	if err := s.Run(context.Background()); err == nil {
		t.Fatal("second Run should fail")
	}
	late := &fakeCollector{name: "fake:late:metrics", target: "late", tier: domain.TierMetrics, collect: okResult("late", domain.TierMetrics)}
	s.Add(entry(late, 5*time.Millisecond, time.Second))
	s.Add(domain.ScheduledCollector{}) // nil collector ignored
	waitFor(t, 2*time.Second, func() bool { return len(rec.byTarget("late")) >= 2 })
	stop()
}

func TestInterval(t *testing.T) {
	var zero config.Intervals
	cases := map[domain.Tier]time.Duration{
		domain.TierLiveness: 10 * time.Second,
		domain.TierMetrics:  15 * time.Second,
		domain.TierHeavy:    5 * time.Minute,
		domain.TierStream:   2 * time.Second,
		domain.Tier("???"):  15 * time.Second,
	}
	for tier, want := range cases {
		if got := Interval(zero, tier); got != want {
			t.Errorf("Interval(zero, %s) = %s, want %s", tier, got, want)
		}
	}
	cfg := config.Intervals{Liveness: config.Duration(3 * time.Second), Heavy: config.Duration(time.Minute), Timeout: config.Duration(time.Second)}
	if got := Interval(cfg, domain.TierLiveness); got != 3*time.Second {
		t.Errorf("liveness = %s", got)
	}
	if got := Interval(cfg, domain.TierHeavy); got != time.Minute {
		t.Errorf("heavy = %s", got)
	}
	if Timeout(cfg) != time.Second || Timeout(zero) != DefaultTimeout {
		t.Error("Timeout helper")
	}
}

// The scheduler takes a failing collector's target and tier from its
// ScheduledCollector entry, never from its name.
func TestSchedulerUsesEntryTargetAndTier(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	f := &fakeCollector{name: "not-parsed:x:metrics", target: "entry-target", tier: domain.TierLiveness,
		collect: func(context.Context) (domain.CollectResult, error) { return domain.CollectResult{}, errors.New("down") }}
	s.Add(entry(f, 10*time.Millisecond, time.Second))
	stop := runScheduler(t, s)
	waitFor(t, 2*time.Second, func() bool { return len(rec.byTarget("entry-target")) >= 1 })
	stop()
	r := rec.byTarget("entry-target")[0]
	if r.Tier != domain.TierLiveness || r.Up == nil || *r.Up {
		t.Fatalf("got %+v, want liveness Up=false for entry-target", r)
	}
	if n := len(rec.byTarget("x")); n != 0 {
		t.Fatalf("name must not be parsed for a target, got %d results for x", n)
	}
}

func TestSchedulerDeliversLateResult(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	var n atomic.Int32
	slow := &fakeCollector{name: "docker:app:liveness", target: "app", tier: domain.TierLiveness, collect: func(ctx context.Context) (domain.CollectResult, error) {
		if n.Add(1) == 1 {
			time.Sleep(80 * time.Millisecond) // well past the 20ms timeout, ignoring ctx
			up := true
			return domain.CollectResult{Target: "app", Tier: domain.TierLiveness, Up: &up,
				Changes: []domain.ChangeEvent{{Target: "app", Kind: domain.ChangeContainerRestart}}}, nil
		}
		return domain.CollectResult{Target: "app", Tier: domain.TierLiveness}, nil
	}}
	s.Add(entry(slow, 10*time.Millisecond, 20*time.Millisecond))
	stop := runScheduler(t, s)
	waitFor(t, 2*time.Second, func() bool {
		for _, r := range rec.byTarget("app") {
			if len(r.Changes) == 1 {
				return true
			}
		}
		return false
	})
	stop()
	got := rec.byTarget("app")
	if got[0].Up == nil || *got[0].Up {
		t.Fatalf("timeout must first deliver Up=false: %+v", got[0])
	}
	for _, r := range got {
		if len(r.Changes) == 1 {
			if r.Up != nil {
				t.Fatalf("late result must not carry Up: %+v", r)
			}
			if r.Changes[0].Kind != domain.ChangeContainerRestart {
				t.Fatalf("change lost: %+v", r.Changes)
			}
		}
	}
	if m := slow.maxConc.Load(); m != 1 {
		t.Fatalf("max concurrency = %d, want 1", m)
	}
}

func TestSchedulerHungLivenessKeepsReportingDown(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	release := make(chan struct{})
	defer close(release)
	hang := &fakeCollector{name: "redis:cache:liveness", target: "cache", tier: domain.TierLiveness, collect: func(context.Context) (domain.CollectResult, error) {
		<-release
		return domain.CollectResult{}, nil
	}}
	s.Add(entry(hang, 5*time.Millisecond, 10*time.Millisecond))
	stop := runScheduler(t, s)
	// 1 timeout result + one Up=false per skipped tick.
	waitFor(t, 2*time.Second, func() bool { return len(rec.byTarget("cache")) >= SkipWarnThreshold+3 })
	stop()
	if c := hang.calls.Load(); c != 1 {
		t.Fatalf("calls = %d, want 1", c)
	}
	for _, r := range rec.byTarget("cache") {
		if r.Up == nil || *r.Up || r.Tier != domain.TierLiveness {
			t.Fatalf("want Up=false liveness samples, got %+v", r)
		}
	}
}

func TestSchedulerHungMetricsNoFakeResults(t *testing.T) {
	rec := &recorder{}
	s := NewScheduler(rec.sink, nil, WithMaxJitter(0))
	release := make(chan struct{})
	defer close(release)
	hang := &fakeCollector{name: "mysql:db:metrics", target: "db", tier: domain.TierMetrics, collect: func(context.Context) (domain.CollectResult, error) {
		<-release
		return domain.CollectResult{}, nil
	}}
	s.Add(entry(hang, 5*time.Millisecond, 10*time.Millisecond))
	stop := runScheduler(t, s)
	time.Sleep(80 * time.Millisecond)
	stop()
	if n := len(rec.byTarget("db")); n != 0 {
		t.Fatalf("hung metrics collector must not produce results, got %d", n)
	}
}

// Regression (verify A/D3): Run must not return while a Collect call is still
// in flight, so the daemon can Close collector resources right after Run.
func TestSchedulerRunWaitsForInflightCollect(t *testing.T) {
	s := NewScheduler(nil, nil, WithMaxJitter(0))
	entered := make(chan struct{})
	var finished atomic.Bool
	slow := &fakeCollector{name: "log:app:stream", target: "app", tier: domain.TierStream, collect: func(ctx context.Context) (domain.CollectResult, error) {
		close(entered)
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond) // cleanup after cancellation
		finished.Store(true)
		return domain.CollectResult{}, ctx.Err()
	}}
	s.Add(entry(slow, time.Hour, time.Second))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if !finished.Load() {
		t.Fatal("Run returned while Collect was still in flight")
	}
}

// The shutdown wait is bounded: a collector ignoring cancellation is
// abandoned after the shutdown deadline (and after timeout + grace).
func TestSchedulerShutdownWaitBounded(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	for _, tc := range []struct {
		name string
		opts []Option
		want time.Duration
	}{
		{"deadline", []Option{WithShutdownDeadline(50 * time.Millisecond)}, 50 * time.Millisecond},
		{"timeout+grace", nil, 30*time.Millisecond + shutdownGrace},
		{"no wait", []Option{WithShutdownDeadline(0)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScheduler(nil, nil, append([]Option{WithMaxJitter(0)}, tc.opts...)...)
			entered := make(chan struct{}, 1)
			hang := &fakeCollector{name: "x:hang:metrics", target: "hang", tier: domain.TierMetrics, collect: func(context.Context) (domain.CollectResult, error) {
				entered <- struct{}{}
				<-release // ignores ctx on purpose
				return domain.CollectResult{}, nil
			}}
			s.Add(entry(hang, time.Hour, 30*time.Millisecond))
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- s.Run(ctx) }()
			<-entered
			start := time.Now()
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not return")
			}
			el := time.Since(start)
			if el < tc.want || el > tc.want+time.Second {
				t.Fatalf("Run returned after %s, want about %s", el, tc.want)
			}
		})
	}
}
