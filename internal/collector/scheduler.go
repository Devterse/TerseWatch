// Package collector runs the configured collectors on their tier cadence and
// holds small helpers shared by the collector implementations (tiered
// intervals, a bounded file tailer).
//
// Fault isolation is a hard rule: a failing, panicking or hanging collector
// must never stop or delay any other collector, nor the sink.
package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// Default tier intervals, used when the config value is zero.
const (
	DefaultLivenessInterval = 10 * time.Second
	DefaultMetricsInterval  = 15 * time.Second
	DefaultHeavyInterval    = 5 * time.Minute
	DefaultStreamInterval   = 2 * time.Second
	DefaultTimeout          = 5 * time.Second
	defaultMaxJitter        = time.Second
	// DefaultShutdownDeadline caps how long Run waits, after its context is
	// cancelled, for Collect calls still in flight.
	DefaultShutdownDeadline = 10 * time.Second
	// shutdownGrace is added to the longest collector timeout to bound the
	// shutdown wait (a well-behaved collector returns as soon as its context
	// is cancelled, which happens at shutdown).
	shutdownGrace = time.Second
	// SkipWarnThreshold is the number of consecutive ticks skipped because
	// the previous call is still running after which a hung collector is
	// logged at Warn.
	SkipWarnThreshold = 3
)

// Interval returns the configured interval of a tier (falling back to the
// documented defaults when unset).
func Interval(cfg config.Intervals, tier domain.Tier) time.Duration {
	pick := func(v config.Duration, def time.Duration) time.Duration {
		if v.D() > 0 {
			return v.D()
		}
		return def
	}
	switch tier {
	case domain.TierLiveness:
		return pick(cfg.Liveness, DefaultLivenessInterval)
	case domain.TierHeavy:
		return pick(cfg.Heavy, DefaultHeavyInterval)
	case domain.TierStream:
		return pick(cfg.Stream, DefaultStreamInterval)
	default:
		return pick(cfg.Metrics, DefaultMetricsInterval)
	}
}

// Timeout returns the configured per-collect timeout (default 5s).
func Timeout(cfg config.Intervals) time.Duration {
	if cfg.Timeout.D() > 0 {
		return cfg.Timeout.D()
	}
	return DefaultTimeout
}

// Option customises a Scheduler.
type Option func(*Scheduler)

// WithMaxJitter bounds the random start delay of each collector (default 1s,
// further capped at half the interval). Zero disables jitter.
func WithMaxJitter(d time.Duration) Option {
	return func(s *Scheduler) { s.maxJitter = d }
}

// WithShutdownDeadline caps how long Run waits for in-flight Collect calls
// after its context is cancelled (default 10s). The wait is further bounded
// by the longest collector timeout plus a 1s grace. Zero or negative makes
// Run return without waiting.
func WithShutdownDeadline(d time.Duration) Option {
	return func(s *Scheduler) { s.shutdownDeadline = d }
}

// Scheduler runs every added collector in its own goroutine at its interval.
// The sink is called concurrently from several goroutines and must be safe
// for concurrent use.
type Scheduler struct {
	sink      func(context.Context, domain.CollectResult)
	logger    *slog.Logger
	maxJitter time.Duration
	now       func() time.Time
	// shutdownDeadline bounds the wait for in-flight collects in Run.
	shutdownDeadline time.Duration

	mu         sync.Mutex
	entries    []domain.ScheduledCollector
	runCtx     context.Context // non-nil while Run is active
	started    bool
	maxTimeout time.Duration  // longest effective timeout of started collectors
	wg         sync.WaitGroup // collector loops
	inflight   sync.WaitGroup // Collect calls (including timed-out ones)
}

// NewScheduler builds a scheduler delivering every result to sink.
func NewScheduler(sink func(context.Context, domain.CollectResult), logger *slog.Logger, opts ...Option) *Scheduler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if sink == nil {
		sink = func(context.Context, domain.CollectResult) {}
	}
	s := &Scheduler{sink: sink, logger: logger, maxJitter: defaultMaxJitter, now: time.Now, shutdownDeadline: DefaultShutdownDeadline}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Add registers a collector. Collectors added while Run is active start
// immediately; collectors with a nil Collector are ignored.
func (s *Scheduler) Add(sc domain.ScheduledCollector) {
	if sc.Collector == nil {
		s.logger.Warn("scheduler: ignoring nil collector")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, sc)
	if s.runCtx != nil && s.runCtx.Err() == nil {
		s.start(s.runCtx, sc)
	}
}

// Run starts all collectors and blocks until ctx is done. It returns nil on
// a normal shutdown. Collect calls still in flight are cancelled through
// their context and Run waits for them to return, bounded by the longest
// collector timeout plus a 1s grace and by the shutdown deadline (default
// 10s), so the caller can safely release collector resources (Close) after
// Run returns. A collector that ignores cancellation beyond that bound is
// logged and abandoned.
func (s *Scheduler) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("scheduler: Run called twice")
	}
	s.started = true
	s.runCtx = ctx
	for _, sc := range s.entries {
		s.start(ctx, sc)
	}
	s.mu.Unlock()

	<-ctx.Done()
	s.wg.Wait() // no new Collect call starts after this
	s.waitInflight()
	return nil
}

// waitInflight waits for Collect calls still running at shutdown.
func (s *Scheduler) waitInflight() {
	s.mu.Lock()
	bound := min(s.maxTimeout+shutdownGrace, s.shutdownDeadline)
	s.mu.Unlock()
	if s.shutdownDeadline <= 0 {
		return
	}
	done := make(chan struct{})
	go func() {
		s.inflight.Wait()
		close(done)
	}()
	t := time.NewTimer(bound)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		s.logger.Warn("scheduler: collectors still running at shutdown, not waiting any longer", "waited", bound)
	}
}

// start must be called with s.mu held.
func (s *Scheduler) start(ctx context.Context, sc domain.ScheduledCollector) {
	if sc.Interval <= 0 {
		sc.Interval = DefaultMetricsInterval
	}
	if sc.Timeout <= 0 {
		sc.Timeout = min(sc.Interval, DefaultTimeout)
	}
	s.maxTimeout = max(s.maxTimeout, sc.Timeout)
	r := &runner{s: s, sc: sc, name: safeName(sc.Collector), target: sc.Target, tier: sc.Tier}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		r.loop(ctx)
	}()
}

// runner is the per-collector loop state.
type runner struct {
	s      *Scheduler
	sc     domain.ScheduledCollector
	name   string
	target string
	tier   domain.Tier

	busy    atomic.Bool // a Collect call is in flight (possibly timed out)
	failing bool        // only touched by the loop goroutine
	skips   int         // consecutive skipped ticks; loop goroutine only
}

func (r *runner) loop(ctx context.Context) {
	if j := r.jitter(); j > 0 {
		t := time.NewTimer(j)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
	r.tick(ctx)
	ticker := time.NewTicker(r.sc.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.tick(ctx)
		}
	}
}

func (r *runner) jitter() time.Duration {
	maxJ := min(r.s.maxJitter, r.sc.Interval/2)
	if maxJ <= 0 {
		return 0
	}
	return rand.N(maxJ) //nolint:gosec // G404: scheduling jitter, not a security value
}

type outcome struct {
	res      domain.CollectResult
	err      error
	panicked bool
}

// tick runs one Collect call under the per-collector timeout. A collector is
// never run concurrently with itself: if the previous call (even one that
// already timed out) has not returned yet, the tick is skipped.
//
// If a call outlives its timeout, the tick reports the timeout immediately
// and the call's eventual ("late") result is still delivered when it returns,
// because the collector has already advanced its previous-value state and
// the change events it found would otherwise be lost.
func (r *runner) tick(ctx context.Context) {
	if !r.busy.CompareAndSwap(false, true) {
		r.skipped(ctx)
		return
	}
	if r.skips > 0 {
		if r.skips >= SkipWarnThreshold {
			r.s.logger.Info("collector running again after skipped ticks", "collector", r.name, "skipped", r.skips)
		}
		r.skips = 0
	}
	cctx, cancel := context.WithTimeout(ctx, r.sc.Timeout)

	// claimed decides, exactly once, whether the tick (on time) or the
	// collect goroutine (late) delivers the result.
	var claimed atomic.Bool
	done := make(chan outcome, 1)
	r.s.inflight.Add(1)
	go func() {
		defer r.s.inflight.Done()
		defer r.busy.Store(false) // released only after any late delivery
		defer cancel()
		out := r.safeCollect(cctx)
		if claimed.CompareAndSwap(false, true) {
			done <- out
			return
		}
		r.deliverLate(ctx, out)
	}()

	var out outcome
	select {
	case out = <-done:
	case <-cctx.Done():
		if !claimed.CompareAndSwap(false, true) {
			out = <-done // finished right at the deadline: on time after all
			break
		}
		if ctx.Err() != nil {
			return // shutting down
		}
		out = outcome{err: fmt.Errorf("collect timed out after %s: %w", r.sc.Timeout, cctx.Err())}
	}
	if ctx.Err() != nil {
		return
	}
	r.deliver(ctx, out)
}

// skipped handles a tick skipped because the previous call is still running.
// Only called from the loop goroutine.
func (r *runner) skipped(ctx context.Context) {
	r.skips++
	switch r.skips {
	case SkipWarnThreshold:
		r.s.logger.Warn("collector hung: still running, ticks skipped", "collector", r.name, "skipped", r.skips)
	default:
		r.s.logger.Debug("collector still running, tick skipped", "collector", r.name, "skipped", r.skips)
	}
	if r.tier != domain.TierLiveness || r.target == "" {
		return
	}
	// Keep liveness samples flowing so incidents can fire / stay open.
	down := false
	r.safeSink(ctx, domain.CollectResult{Target: r.target, Tier: domain.TierLiveness, At: r.s.now(), Up: &down})
}

// deliverLate delivers the result of a call that finished after its timeout.
// The timeout was already reported (and for liveness Up=false delivered), so
// Up is dropped; metrics, changes and logs are kept. It runs on the collect
// goroutine and must not touch loop-only state.
func (r *runner) deliverLate(ctx context.Context, out outcome) {
	if ctx.Err() != nil {
		return
	}
	res := out.res
	res.Up = nil
	if res.Empty() {
		return
	}
	if res.Target == "" {
		res.Target = r.target
	}
	if res.Tier == "" {
		res.Tier = r.tier
	}
	if res.At.IsZero() {
		res.At = r.s.now()
	}
	if res.Target == "" {
		return
	}
	r.s.logger.Info("delivering late collect result", "collector", r.name, "changes", len(res.Changes), "err", out.err)
	r.safeSink(ctx, res)
}

func (r *runner) safeCollect(ctx context.Context) (out outcome) {
	defer func() {
		if p := recover(); p != nil {
			out = outcome{err: fmt.Errorf("collector panic: %v", p), panicked: true}
			r.s.logger.Error("collector panicked", "collector", r.name, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
		}
	}()
	res, err := r.sc.Collector.Collect(ctx)
	return outcome{res: res, err: err}
}

func (r *runner) deliver(ctx context.Context, out outcome) {
	res := out.res
	if res.Target == "" {
		res.Target = r.target
	}
	if res.Tier == "" {
		res.Tier = r.tier
	}
	if res.At.IsZero() {
		res.At = r.s.now()
	}

	if out.err != nil {
		if !r.failing {
			r.s.logger.Warn("collect failed", "collector", r.name, "target", res.Target, "err", out.err)
		} else {
			r.s.logger.Debug("collect still failing", "collector", r.name, "target", res.Target, "err", out.err)
		}
		r.failing = true
		if res.Tier == domain.TierLiveness {
			down := false
			res.Up = &down
		} else if res.Empty() { // Up is nil here: not a liveness result
			return // nothing useful to deliver
		}
	} else {
		if r.failing {
			r.s.logger.Info("collect recovered", "collector", r.name, "target", res.Target)
		}
		r.failing = false
		if res.Tier == domain.TierLiveness && res.Up == nil {
			up := true
			res.Up = &up
		}
	}
	if res.Target == "" {
		r.s.logger.Warn("dropping result without target", "collector", r.name)
		return
	}
	r.safeSink(ctx, res)
}

func (r *runner) safeSink(ctx context.Context, res domain.CollectResult) {
	defer func() {
		if p := recover(); p != nil {
			r.s.logger.Error("sink panicked", "collector", r.name, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
		}
	}()
	r.s.sink(ctx, res)
}

func safeName(c domain.Collector) (name string) {
	defer func() {
		if recover() != nil {
			name = fmt.Sprintf("%T", c)
		}
	}()
	if n := c.Name(); n != "" {
		return n
	}
	return fmt.Sprintf("%T", c)
}

// Entry builds the ScheduledCollector of c for target on tier, with the
// tier's configured interval and the configured timeout. Every collector
// package builds its TargetSet entries with it, so the scheduler always
// knows a failing collector's target and tier.
func Entry(c domain.Collector, target string, tier domain.Tier, iv config.Intervals) domain.ScheduledCollector {
	return domain.ScheduledCollector{Collector: c, Target: target, Tier: tier, Interval: Interval(iv, tier), Timeout: Timeout(iv)}
}
